package dispatch

import (
	"fmt"

	"shingo/protocol"
	"shingocore/dispatch/plan"
	"shingocore/domain"
	"shingocore/store"
	"shingocore/store/bins"
	"shingocore/store/nodes"
	"shingocore/store/orders"
)

// The dispatch face of the planner's bin picker (plan.Finder.Pick holds the
// tier cascade, the type derivation, the loader pool and the eligibility
// calls). What stays here is what only dispatch can say: the order adapter
// (FindSource reads an order's fields, sourcing intent and dig asker) and the
// translation of the planner's verdict into dispatch's queue vocabulary
// (QueueCause, QueueParams), whose names and releasers are queue_cause.go's.

// The finder's vocabulary, re-exported so every caller keeps its spelling.
type (
	Intent     = plan.Intent
	SourceNeed = plan.Need
	Outcome    = plan.Outcome
	FinderDB   = plan.FinderDB
)

const (
	IntentFull  = plan.IntentFull
	IntentEmpty = plan.IntentEmpty

	OutcomeFound      = plan.OutcomeFound
	OutcomeWait       = plan.OutcomeWait
	OutcomeReshuffle  = plan.OutcomeReshuffle
	OutcomeStructural = plan.OutcomeStructural
)

var _ FinderDB = (*store.DB)(nil)

// SourceResult is the closed result of FindSource. Bin and Node are returned
// together on OutcomeFound so the caller does not re-resolve the node. It is
// the planner's plan.Plan with the verdict spelled in dispatch's queue
// vocabulary; sourceResultOf is the one translation.
type SourceResult struct {
	Outcome Outcome

	// OutcomeFound.
	Bin  *bins.Bin
	Node *nodes.Node

	// OutcomeWait: the structured category the order is parked under + the
	// params the operator sentence is generated from. Cause is the
	// engineer-only scope tag (which tier waited); the sentence is built by the
	// caller from QueueCode + QueueParams.
	QueueCode   protocol.QueueCode
	QueueCause  QueueCause
	QueueParams QueueParams

	// OutcomeReshuffle: the buried bin + its slot/lane for reshuffle planning.
	Buried *BuriedError

	// OutcomeStructural: TermCode is the planningError code the intake caller
	// re-raises verbatim (the queue_reason/skip-reason strings are a persisted,
	// compared contract); Err is the underlying error. The scanner maps any
	// structural outcome to its "structural" fail path.
	TermCode string
	Err      error

	// ForeignCarrier is plan.Plan's: a full taken into storage on a carrier its
	// part may not ride. The door stores it held (holdFullOnForeignCarrier).
	ForeignCarrier bool

	// PassedOver is plan.Plan's: FIFO's bin, when Need.LiftFrom took another so
	// a swap's returning carrier can land (noteSwapThroughBuffer).
	PassedOver *bins.Bin
}

// sourceResultOf translates a plan into dispatch's vocabulary. The cause is the
// same string under dispatch's name (TestPlanCausesAreDeclaredQueueCauses holds
// every planner cause to a declared QueueCause), and the params copy field for
// field.
func sourceResultOf(p plan.Plan) SourceResult {
	return SourceResult{
		Outcome:     p.Outcome,
		Bin:         p.Bin,
		Node:        p.Node,
		QueueCode:   p.QueueCode,
		QueueCause:  queueCauseOf(p.Cause),
		QueueParams: queueParamsOf(p.Params),
		Buried:      p.Buried,
		TermCode:    p.TermCode,
		Err:         p.Err,

		ForeignCarrier: p.ForeignCarrier,
		PassedOver:     p.PassedOver,
	}
}

// SourceFinder is the shared source-finding engine: the planner's picker, as
// dispatch calls it.
type SourceFinder struct {
	picker *plan.Finder
	db     FinderDB
}

// NewSourceFinder constructs a SourceFinder. resolver may be nil — the NGRP tier
// self-guards on it, exactly as the intake planners do (s.resolver != nil).
func NewSourceFinder(db FinderDB, resolver NodeResolver, dbg func(string, ...any)) *SourceFinder {
	return &SourceFinder{picker: plan.NewFinder(db, resolver, dbg), db: db}
}

// FindSourceForNeed runs the tier cascade for one NEED (plan.Finder.Pick) and
// answers in dispatch's vocabulary.
func (f *SourceFinder) FindSourceForNeed(need SourceNeed) SourceResult {
	return sourceResultOf(f.picker.NoToteCarrier(need, f.picker.Pick(need)))
}

// WantedHeight is the height the tier cascade ranks need's empties by
// (plan.Finder.WantedHeight).
func (f *SourceFinder) WantedHeight(need SourceNeed) domain.Height {
	return f.picker.WantedHeight(need)
}

// FindSource runs the tier cascade for one order and one intent and returns a
// closed outcome. It does not claim, transition or write. Tiers, in intake's
// order, so replay and intake agree:
//
//	NGRP/LANE source          resolver.Resolve, classified     full intent
//	dedicated-loader pool     sourceFromDedicatedLoader        Drain/Fill
//	group/lane-scoped empty   FindEmptyCompatibleBinInGroup    empty intent
//	concrete-node candidate   ListBinsByNode                   move-shaped; a full naming a node
//	plant-wide fallback       FindSourceBinFIFO / FindEmptyCompatibleBin
//	post-find buried check    IsSlotInTurn                     empty intent
//
// A move sources node-locally (the NGRP, loader and concrete-node tiers); a
// retrieve_empty scoped to a synthetic source and an NGRP capacity or buried
// error queue (or reshuffle) scoped; none of these reach the plant-wide
// fallback. The order's want is the need's height, and a pull of tops &
// bottoms is asked as the press it names (protocol.OrderRequest.ProcessNode).
func (f *SourceFinder) FindSource(order *orders.Order, intent Intent) SourceResult {
	return f.FindSourceForNeed(sourceNeedOf(order, intent))
}

// sourceNeedOf is the need an order's demand states for one intent, as
// FindSource asks it: a fresh pull of the same demand asks the same need
// (Dispatcher.freshPullGets).
func sourceNeedOf(order *orders.Order, intent Intent) SourceNeed {
	return SourceNeed{
		SourceNode:   order.SourceNode,
		PayloadCode:  order.PayloadCode,
		DeliveryNode: order.DeliveryNode,
		Intent:       intent,
		// Move-shaped: a node-local source relocates the bin AT a concrete
		// source node and never scans plant-wide. Keyed on the sourcing intent
		// data (SourceIntentLocal), stamped at intake, never on OrderType.
		NodeLocal: order.SourceIntent == SourceIntentLocal,
		// Both read straight off the order, never re-derived: the values are in
		// hand here, and a per-step lookup would put a database round trip inside
		// the tier cascade for something the caller was already holding.
		OriginID:    order.OriginID,
		ProcessNode: order.ProcessNode,
		// Where the carrier is set down: what the empty type decider reads.
		SetDownNode: order.DeliveryNode,
		// The asker: the empty tiers read it, and without it a compound parent
		// is excluded from its own dig, blind to the carrier that dig uncovered.
		Asker:  digAskerFor(order),
		Height: order.Want,
	}
}

// pressFor answers a pull of tops & bottoms of part to outside in one read
// (store FedPressFor): the fed press whose outside it is and whose claim
// carries the part, or the sentence it is refused with when there is none.
// err is a read that did not answer, which is no refusal. Which carrier type
// it brings is no question here: the ordinary derivation chooses among the
// part's own (Finder.wantedEmpty). Its asker is the intake guard
// (decideTransport).
func pressFor(db FinderDB, part, outside string) (press, refusal string, err error) {
	if press, err = db.FedPressFor(part, outside); err != nil || press != "" {
		return press, "", err
	}
	return "", fmt.Sprintf("%s is not the outside position of a line fed with %s", outside, part), nil
}

// queueCauseOf names a planner cause in dispatch's queue vocabulary: the same
// string, a change of type and not of meaning.
// PIN: TestPlanCausesAreDeclaredQueueCauses
func queueCauseOf(c plan.Cause) QueueCause { return QueueCause(c) }

// queueParamsOf copies a planner verdict's params into the queue params the
// operator sentence is built from.
func queueParamsOf(p plan.Params) QueueParams {
	return QueueParams{
		Payload:        p.Payload,
		Kind:           p.Kind,
		Group:          p.Group,
		Reserved:       p.Reserved,
		SourceMissing:  p.SourceMissing,
		CarrierRefused: p.CarrierRefused,
		NoToteCarrier:  p.NoToteCarrier,
		Destination:    p.Destination,
		BlockingBins:   p.BlockingBins,
		InboundOrders:  p.InboundOrders,
		AtLevel:        p.AtLevel,
	}
}

// ForecastPick is the pick a door would make for need, made for a place with
// no order (the forecaster): the same finder, Asker domain.Anyone (the zero
// value, which every dig excludes), nothing held. The planner writes nothing.
// PIN: TestForecast_ARunningCellIsForecastAndHoldsNothing
func (d *Dispatcher) ForecastPick(need SourceNeed) SourceResult {
	return d.finder.FindSourceForNeed(need)
}
