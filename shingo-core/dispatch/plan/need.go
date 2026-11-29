package plan

import (
	"shingo/protocol"
	"shingocore/dispatch/binresolver"
	"shingocore/domain"
	"shingocore/store/bins"
	"shingocore/store/loaders"
	"shingocore/store/nodes"
)

// need.go — the planner's vocabulary: what a caller ASKS for (Need, Intent,
// Given), what it GETS BACK (Plan, Outcome and the verdict), and the store surface
// the picker is allowed to read (FinderDB, part of Reader).
//
// Dispatch keeps its names for them as aliases (SourceNeed) or as a translation of
// the verdict into its queue vocabulary (SourceResult).
//
// WHAT A PLAN DOES NOT CARRY YET, AND WHY (v4 §2.9 law 5: every new fact names
// its reader in the same change). Contention ("who else wants it") arrives with
// the friction view (D2), and a rank key with the comparator (C2b/D3); neither
// has a reader in B1, so neither is declared. A plan's destination and legs are
// answered by the planner's other parts (Planner.StoreDestination,
// Planner.ComplexSteps, TransportLegs) and are gathered into one Plan when the
// builder that reads them lands (B2).

// Intent distinguishes what kind of bin the caller needs. It is keyed on the
// order's data, never on OrderType==Complex or StepsJSON.
//
// FindSource has exactly two callers — PlanningService (simple retrieve /
// retrieve_empty / move intake) and the fulfillment scanner's replay. The
// Allocator is NOT one of them: it sources complex orders through its own
// findAvailableForNeed, which reads a single node. Do not assume complex
// pickups are covered by anything in this file.
type Intent int

const (
	// IntentFull needs a bin holding the order's payload (retrieve, move).
	IntentFull Intent = iota
	// IntentEmpty needs an empty compatible carrier (retrieve_empty), at the
	// height the need states (Need.Height) or the one derived where it is set
	// down.
	IntentEmpty
)

// Need is the need-shaped input to the finder: WHAT is required and
// WHERE it may come from, with no *orders.Order attached. It exists because
// the finder used to derive its scoping from order fields, and a complex
// order's fields describe the ORDER, not the individual source need -- a
// complex pickup fed through the order-shaped entry point read as
// SourceIntentFull and fell through to the tier-5 plant-wide scan while
// steps_json still drove the robot to the step node.
//
// NodeLocal makes tier 5 UNREACHABLE BY TYPE: a node-local need queues at its
// node instead of widening plant-wide. That is a parameter now, not a comment.
type Need struct {
	SourceNode   string
	PayloadCode  string
	DeliveryNode string
	Intent       Intent
	NodeLocal    bool

	// Asker is the order this need belongs to, for the dig-lock question — on
	// the NGRP tier AND, as of MG3-1b, on every empty finder.
	//
	// The zero value is domain.Anyone, which every dig excludes. That is
	// the owner-blind reading, and it is the SAFE direction for a need with no
	// order behind it: a caller with nothing to exempt should not walk into a
	// lane somebody is digging.
	//
	// FINDSOURCE ACTUALLY FILLS IT NOW, via digAskerFor. It did not until
	// MG3-1b — this comment promised it and FindSource omitted the field, so
	// every need built there carried Anyone. The consequence was nil while no
	// empty tier read Asker; it became a live trap the moment they did, which is
	// why MG3-0 pinned the omission as a red test and this commit deletes that
	// pin rather than quietly satisfying it.
	//
	// Callers building a need by hand should fill it too when they have an
	// order, or a resuming complex parent cannot see the bin its own dig
	// uncovered.
	Asker domain.DigAsker

	// OriginID is the demand episode this need serves, when it has one.
	//
	// IT IS HOW A TYPE TRAVELS FROM A DECISION TO A SOURCE. The kanban
	// level keeper decides it is short of one carrier TYPE, records that in the
	// episode key, and stamps the episode on the ask; wantedEmpty's first arm
	// reads it back. Nothing else in the plant needs it — every other need
	// derives its type, or has none.
	//
	// FILLED FROM THE ORDER IN FindSource, never looked up per step. The field is
	// already in the caller's hand, and a per-step read would put a database
	// round trip inside the tier cascade for a value the caller was holding.
	// Blank for every non-keeper order, which is nearly all of them.
	OriginID string

	// episode is the origin's open kanban episode once read: Pick reads it at
	// most once and hands it down, so the type and the fence share one statement
	// (Finder.keeperAsk). nil is not read yet.
	episode *nodes.KanbanEpisode

	// ProcessNode is the equipment position this need is being sourced FOR: the
	// asker, the order's own process node, never where the carrier goes.
	//
	// Strict sourcing reads it: "may this asker take an empty out of that
	// kanban" is a question about the PROCESS (emptyFenceFor,
	// GroupFencesAsker), and so does the outside-its-group audit. Filled from
	// the order alongside OriginID, with no per-step reads.
	//
	// BLANK MEANS OUTSIDER, which is the correct default for everyone except
	// the keeper — and the keeper is exempted on its ORIGIN rather than on this
	// field, precisely because its own needs carry no process (SYNTH round 2 §2).
	//
	// A complex leg's next dropoff is not its asker: an index refill sets its
	// empty down on the paired node, for the press. Pin:
	// TestStrictGroup_ComplexLegToThePairedNodeIsNotFencedForItsSupportedPress.
	ProcessNode string

	// SetDownNode is where the carrier is set down next: a simple order's
	// delivery node, a complex leg's next dropoff (NextDropoffNode). The empty
	// type decider reads what fits there (typeFromDestinationPosition). Blank
	// is no destination fact. Pin:
	// TestPlainRetrieveEmpty_TypedByItsDestinationsOneAdmittedType.
	SetDownNode string

	// Order is the order this need is planned FOR, when there is one and the
	// plan's own earlier steps count: the one credit's own half (ClearAtStep,
	// CreditOwn) asks what THIS order's earlier pickups take (BinsAtStep). 0 at intake, where no row
	// exists yet, and that keeps intake's answers exactly as they were.
	Order int64
	// Sibling is the leg's swap sibling, for the credit a sibling's lift gives
	// (ClearAtStep): the pass's partner when the pass formed the pair and handed
	// it over (the leg that runs second), else the stored sibling, read only
	// when asked (vacated.go). nil for every need that is not a swap leg's.
	Sibling *Sibling

	// LiftFrom narrows a dedicated-loader pick to bins standing on these
	// position nodes: the spots a swap's returning carrier can land on once
	// this leg lifts from one of them. FIFO ranks what is left, and when no
	// eligible bin stands on them the pick is FIFO's own (the return then
	// waits, as before). nil for every need but the supply of a swap whose
	// returning carrier has nowhere else to land (Dispatcher.returnLiftFrom).
	LiftFrom []int64
	// Height is the height the empty is wanted at, stated by its asker (the
	// order's want, FindSource): the zero value states none, and the height
	// derives where the carrier is set down, as it always has. Stated, the need
	// is EXACT: it takes that height or waits, never a partial to finish (tier
	// 2b) and never the plant-wide scan (tier 5). Its carrier type derives as
	// any empty's does (Finder.wantedEmpty). A pull of tops & bottoms states
	// TopsAndBottomsOnly.
	Height domain.Height

	// underWait marks a complex step walk's pickup that a station wait is held
	// under (waitHeldAtPickup): the robot is sent to stand under the bin it
	// lifts, so a bin it cannot reach is dug out before the order goes
	// (stepNodeAt's empty arm), as a full's always was through the resolver.
	// Set only by the walks; the finder never reads it.
	underWait bool
	// trade is the group pick's first rung for a drop this walk resolves into a
	// node group (DropNeed.Trade): set only by the dispatch pass's re-made
	// choice (ReComplexSteps), read only by stepNodeAt's store arm.
	trade binresolver.TradeFunc
}

// Exact reports whether the need states the height its empty is wanted at
// (Need.Height).
func (n Need) Exact() bool { return n.Height != (domain.Height{}) }

// Outcome is the closed disposition set FindSource returns.
type Outcome int

const (
	// OutcomeFound — a bin was located; Bin and Node are both set.
	OutcomeFound Outcome = iota
	// OutcomeWait — no bin available now; the caller queues with QueueReason.
	OutcomeWait
	// OutcomeReshuffle — the only candidate is buried; Buried carries the plan input.
	OutcomeReshuffle
	// OutcomeStructural — a permanent/terminal failure; TermCode + Err describe it.
	OutcomeStructural
)

// Plan is the picker's answer to one Need: a bin and the node it stands on, or
// the reason there is none (v4 §2.3, "satisfiable, or missing X"). Bin and Node
// are returned together on OutcomeFound so the caller never re-resolves the node
// (which deleted two of the scanner's three ad-hoc rollbacks).
type Plan struct {
	Outcome Outcome

	// OutcomeFound.
	Bin  *bins.Bin
	Node *nodes.Node
	// PassedOver is the bin FIFO would have taken, when Need.LiftFrom took
	// another; nil otherwise.
	PassedOver *bins.Bin

	// OutcomeWait: the structured category the need waits under, and the params
	// the operator sentence is generated from. Cause is the engineer-only scope
	// tag (which tier waited). Dispatch parks the order under the same cause, by
	// the same string, in its own queue vocabulary.
	QueueCode protocol.QueueCode
	Cause     Cause
	Params    Params

	// OutcomeReshuffle: the buried bin + its slot/lane for reshuffle planning.
	Buried *binresolver.BuriedError

	// OutcomeStructural: TermCode is the planningError code the intake caller
	// re-raises verbatim (the queue_reason/skip-reason strings are a persisted,
	// compared contract); Err is the underlying error. The scanner maps any
	// structural outcome to its "structural" fail path.
	TermCode string
	Err      error

	// THE GATHERED PLAN (B2). A move's plan (move.go) carries its destination,
	// which the issue writes as the row's delivery node (dispatch.issue). Who
	// takes a stranger's soft hold on the bin is the issue's to decide, from who
	// asked (dispatch.Need.By). The picker leaves it nil.
	//
	// Dest is the node the carrier is put down on: the named node, or the child
	// the planner chose when the named node is a group.
	Dest *nodes.Node
	// Refused is the move's "not satisfiable": which rule said no, for a door
	// with a person waiting. nil when the plan can be carried out.
	Refused *Refusal
	// ForeignCarrier: the found bin is a full on a carrier its part may not
	// ride, taken by a move into storage because nothing lawful stood at the
	// source (finder.go, the node-local arm). The door stores it held.
	ForeignCarrier bool
}

// Given is a fully specified manual move (v4 §2.5): the bin, where it stands
// and where it goes are all named, and the planner VALIDATES that plan instead of
// choosing one (Planner.ValidateMove). It carries the rows the door read for what
// the person named, so validating costs no second read of them.
type Given struct {
	Bin    *bins.Bin
	Source *nodes.Node
	Dest   *nodes.Node
}

// FinderDB is the narrow store surface the finder needs. *store.DB satisfies it
// structurally; the assertion below catches a drift in the store method set, and
// finder tests drop a fake in to prove tier scoping (e.g. "FindSourceBinFIFO is
// never called while the loader pool is empty").
type FinderDB interface {
	GetNodeByDotName(name string) (*nodes.Node, error)
	GetNode(id int64) (*nodes.Node, error)
	// GetSetDownNode is the empty type decider's destination read: the node,
	// and in the same statement the height (layers) an empty of the payload is
	// wanted at there, nil for none (store.DB.GetSetDownNode).
	GetSetDownNode(name, payloadCode string) (*nodes.Node, domain.Height, error)
	ListBinsByNode(nodeID int64) ([]*bins.Bin, error)
	ListBinsByNodes(nodeIDs []int64) ([]*bins.Bin, error)
	FindSourceBinFIFO(payloadCode string, excludeNodeID int64) (*bins.Bin, error)
	FindEmptyCompatibleBin(payloadCode, preferZone string, excludeNodeID int64, fence bins.EmptyFence, asker domain.DigAsker, want domain.Height) (*bins.Bin, error)
	FindEmptyCompatibleBinInGroup(payloadCode string, groupNodeID, excludeNodeID int64, asker domain.DigAsker, want domain.Height) (*bins.Bin, error)
	// A partial to finish: the homes of a part's partials, and the oldest-held
	// partial of the part standing in any of the places named (tier 2b).
	PartialHomesForPayload(payloadCode string) ([]string, error)
	// IsLinePosition: a carrier standing at a claim's line position is that
	// position's own (a press's deck), so its Empty pickup is never a refill.
	IsLinePosition(nodeName string) (bool, error)
	// GetBin reads one bin: a pickup that names its bin (the operator's pick)
	// goes to wherever that bin stands.
	GetBin(id int64) (*bins.Bin, error)
	FindPartialToFinish(payloadCode string, places []string, excludeNodeID int64, asker domain.DigAsker) (*bins.Bin, error)
	FindEmptyBinOfType(binTypeCode, preferZone string, excludeNodeID int64, fence bins.EmptyFence, asker domain.DigAsker, want domain.Height) (*bins.Bin, error)
	FindEmptyBinOfTypeInGroup(binTypeCode string, groupNodeID, excludeNodeID int64, asker domain.DigAsker, want domain.Height) (*bins.Bin, error)
	// The typed finders for a SET of types: a no-mix loader whose payloads may
	// ride more than one carrier type (Finder.wantedEmpty).
	FindEmptyBinOfTypes(binTypeCodes []string, preferZone string, excludeNodeID int64, fence bins.EmptyFence, asker domain.DigAsker, want domain.Height) (*bins.Bin, error)
	FindEmptyBinOfTypesInGroup(binTypeCodes []string, groupNodeID, excludeNodeID int64, asker domain.DigAsker, want domain.Height) (*bins.Bin, error)
	// KanbanEpisodeOf is what an origin's open kanban episode says, one read
	// per Pick (Finder.keeperAsk): its carrier type, the group it fills, which is
	// what keeps a top-off ask from sourcing out of the group it is filling, and
	// that group's sources in rank order.
	KanbanEpisodeOf(originID string) (nodes.KanbanEpisode, error)
	// GroupFencesAsker answers the fence as a DISPOSITION, for a need that named
	// a group explicitly. The plant-wide fence is a filter inside the query; this
	// one has to produce a cause.
	GroupFencesAsker(groupNodeID int64, processNode string) (bool, error)
	// GetEffectiveBinTypes is MG3-4's read: what physically fits at a position,
	// resolved through the inherit chain. One type is a statement; zero or many
	// leave the choice to the cascade's ordering.
	GetEffectiveBinTypes(nodeID int64) ([]*bins.BinType, error)
	// LoadBinTypeRule is the other direction: which carrier types a PART may
	// travel in (payload_bin_types), as opposed to which fit at a node. Read
	// once per door call and judged against every candidate bin.
	LoadBinTypeRule(payloadCode string) (domain.BinTypeRule, error)
	// FedPressFor is a tops & bottoms pull's one read: the fed press whose
	// outside the delivery is and whose claim carries the part, "" for none
	// (dispatch pressFor).
	FedPressFor(part, outside string) (string, error)

	IsSlotAccessible(slotNodeID int64) (bool, error)
	GetLoaderHomeByPositionNode(positionNodeID int64) (*loaders.Home, error)
	// GetLoaderHomeCarriers is the home with the carrier types its payloads may
	// ride (nil = any), one read: the type derivation's home read.
	GetLoaderHomeCarriers(positionNodeID int64) (*loaders.Home, []string, error)
	// GetLoaderHomeAndLayout is the home with its loader's layout, one read: the
	// loader tier's gate.
	GetLoaderHomeAndLayout(positionNodeID int64) (*loaders.Home, string, error)
	GetLoader(id int64) (*loaders.Loader, error)
	ListLoaderHomes(loaderID int64) ([]loaders.Home, error)
	ListLoaderQuotas(loaderID int64) ([]loaders.Quota, error)
	// BinTypeBareOf is the carrier a bare marker stands for: the mix asks the
	// one carrier question (binresolver.CarrierAllowedAt) of a window, which
	// admits a marker where its carrier is listed.
	BinTypeBareOf(binTypeID int64) (*int64, error)
}
