package domain

import (
	"fmt"
	"slices"
	"time"

	"shingo/protocol"
	"shingoedge/domain/flowspec"
)

// Process is one production process at the edge, typically a line or cell
// that runs styles in sequence. It holds the style pointers the changeover
// flow writes (active and target) and the optional counter binding (PLC and
// tag) for automatic UOP tracking. The screens' state words ("Running
// <style>", "Changing over") derive from the two pointers; no word is stored.
type Process struct {
	ID             int64  `json:"id"`
	Name           string `json:"name"`
	Description    string `json:"description"`
	ActiveStyleID  *int64 `json:"active_style_id"`
	TargetStyleID  *int64 `json:"target_style_id,omitempty"`
	CounterPLCName string `json:"counter_plc_name"`
	CounterTagName string `json:"counter_tag_name"`
	CounterEnabled bool   `json:"counter_enabled"`
	// IdentityTagName overrides the part-identity (CATID) tag the monitor
	// reads; "" derives CATID_0N from the counter tag (deriveIdentityTag).
	// IdentityNone = true says the process has no identity tag at all (a PLC
	// whose derived tag reads an address error every boot): nothing is
	// published, monitored or attributed. Two NOT NULL fields whose zero
	// values mean "derive", so a settings save that sends every field as
	// typed cannot switch the monitor off by accident.
	IdentityTagName string `json:"identity_tag_name"`
	IdentityNone    bool   `json:"identity_none"`
	// IdentityWarlinkManaged is set when shingo enabled the identity tag's
	// WarLink publishing: a re-point or "none" unpublishes the old tag only
	// then.
	IdentityWarlinkManaged bool `json:"-"`
	// ChangeoverAutoArm is the process's PLC CATID auto-arm mode; empty or
	// unknown reads as auto (NormalizeChangeoverAutoArm):
	//   "auto"   on a stable, confirmed CATID change that has left the active
	//            style's part set, cut over the changeover already open (past
	//            its gate once a stroke of the incoming part is counted); with
	//            none open, prompt when several styles run the counted part
	//            (catidMonitor.decideWithNoChangeover).
	//   "prompt" only prompt the operator at the change
	//            (catidMonitor.raiseCATIDChangePrompt).
	//   "off"    neither cut over nor prompt.
	// No mode starts a changeover or switches the style: starting one sends
	// robots, and nothing at that seam knows the material exists. A part only
	// another style runs gets the health strip's offer, and a person starts
	// it. PIN: TestAutoCutover_NoChangeoverInProgress_NeverFires,
	// TestAutoSwitch_NeverSwitchesWithoutAChangeover.
	ChangeoverAutoArm string `json:"changeover_auto_arm"`
	// GroupID is the optional process_groups row this process belongs to.
	// nil = "Ungrouped" on the Processes admin page. Pure UI taxonomy —
	// nothing in the runtime reads this column.
	GroupID *int64 `json:"group_id,omitempty"`
	// FlowComposerEnabled is "HMI setup": the per-process switch an engineer
	// turns on to let the floor set styles up on the HMI (pick a part,
	// pick a recipe, move its spots). Off, the station offers the styles
	// and nothing else, and engine.gateRefusal refuses any flow write from it.
	// Add-process does not turn it on.
	FlowComposerEnabled bool      `json:"flow_composer_enabled"`
	CreatedAt           time.Time `json:"created_at"`
	// AutoReorderSwitchHMI: the station board shows this line's auto-reorder
	// switch (engine FlipAutoReorder from the station refuses without it). An
	// engineer allows it in Processes; off on every process until then.
	AutoReorderSwitchHMI bool `json:"auto_reorder_switch_hmi"`
	// AutoReorderLastFlip is the line's newest auto-reorder flip
	// (auto_reorder_flips), read with the row; nil when the line was never
	// flipped. It is the line's switch (AutoReorderOff), and turning it on
	// starts the idle rule's hour (engine/idle_cancel.go).
	AutoReorderLastFlip *AutoReorderFlip `json:"-"`
	// DeletedAt is set on a tombstone: a process the delete kept because
	// history names it. Lists leave it out; a read by id sees it.
	DeletedAt *time.Time `json:"deleted_at,omitempty"`
}

// AutoReorderOff is the flip that switched the line's auto-reorder off, nil
// when the line is on: a line never flipped is on. Both keepers read it beside
// their rows (AutoReorderHeld, KeepStagedHeld); it writes nothing into them.
func (p *Process) AutoReorderOff() *AutoReorderFlip {
	if f := p.AutoReorderLastFlip; f != nil && !f.TurnedOn {
		return f
	}
	return nil
}

// Changeover auto-arm modes for Process.ChangeoverAutoArm.
const (
	// ChangeoverAutoArmAuto cuts over a changeover already open on a stable
	// CATID change that has left the active style; with none open it moves
	// nothing. The default.
	ChangeoverAutoArmAuto = "auto"
	// ChangeoverAutoArmPrompt only prompts the operator.
	ChangeoverAutoArmPrompt = "prompt"
	// ChangeoverAutoArmOff is silent — neither arm nor prompt.
	ChangeoverAutoArmOff = "off"
)

// NormalizeChangeoverAutoArm coerces a persisted/submitted auto-arm value to one
// of the three valid modes. Empty or unknown ⇒ auto, the default.
func NormalizeChangeoverAutoArm(mode string) string {
	switch mode {
	case ChangeoverAutoArmPrompt:
		return ChangeoverAutoArmPrompt
	case ChangeoverAutoArmOff:
		return ChangeoverAutoArmOff
	default:
		return ChangeoverAutoArmAuto
	}
}

// Style is a build configuration that a Process can run — typically a
// part variant that determines which lineside parts apply, what the
// counter delta means, and which NodeClaims are active.
type Style struct {
	ID          int64     `json:"id"`
	Name        string    `json:"name"`
	Description string    `json:"description"`
	ProcessID   int64     `json:"process_id"`
	CreatedAt   time.Time `json:"created_at"`
	// ExpectedCATID is the style's manual part-identity pin, a comma-separated
	// list of the PLC CATIDs its parts stamp on the press; the list is the
	// style's identity set. Empty derives the set from the style's produce
	// claims' catalog CATIDs (Engine.styleCATIDSet). The CATID guard
	// (Engine.guardCatidMismatch) and the auto-arm read that set.
	ExpectedCATID string `json:"expected_catid"`
	// DeletedAt marks a RETIRED style. Non-nil means the operator removed it;
	// the row survives so that changeover history, hourly counts and reporting
	// points keep resolving a name instead of rendering blank, and so the
	// removal can be undone. Pickers exclude these (see liveStyles in
	// store/processes/styles.go); display joins deliberately do not.
	DeletedAt *time.Time `json:"deleted_at,omitempty"`
}

// Node is a process node — one slot in a Process at which material
// is consumed or produced. ProcessNodeID in other tables refers to
// this row's ID. Joined fields (StationName, ProcessName) ride along
// from the read-path JOIN so callers don't have to look them up.
type Node struct {
	// LineCounterID is the station counter this position is counted at; nil =
	// the process's production counter. A binding to a counter that no longer
	// exists reads nil (the list LEFT JOINs line_counters).
	LineCounterID     *int64    `json:"line_counter_id,omitempty"`
	ID                int64     `json:"id"`
	ProcessID         int64     `json:"process_id"`
	OperatorStationID *int64    `json:"operator_station_id,omitempty"`
	CoreNodeName      string    `json:"core_node_name"`
	Code              string    `json:"code"`
	Name              string    `json:"name"`
	Sequence          int       `json:"sequence"`
	Enabled           bool      `json:"enabled"`
	CreatedAt         time.Time `json:"created_at"`
	UpdatedAt         time.Time `json:"updated_at"`
	// DeletedAt marks a RETIRED node — see Style.DeletedAt. Deleting a
	// process_node CASCADEs into changeover_node_tasks, whose process_node_id
	// is NOT NULL, so a hard delete destroys per-node changeover detail with no
	// SET NULL alternative.
	DeletedAt *time.Time `json:"deleted_at,omitempty"`
	// The light-curtain release interlock, per node (a cell can have several
	// screens). Enabled, a release that sends a robot here goes only when
	// CurtainTagName on CurtainPLCName reads CurtainSafeValue, by a direct
	// WarLink read at the click that fails closed (Engine.readCurtain).
	// CurtainSafeValue is nil until someone chooses it, since which value means
	// "released" differs by site: an enabled interlock with none refuses to save
	// (processes.ErrCurtainPolarityUnset) and holds every release. omitempty:
	// every node rides the station poll, and an absent curtain_safe_value reads
	// as not chosen, the same as null. PIN: TestSetNodeCurtain_Refusals.
	CurtainEnabled   bool   `json:"curtain_enabled,omitempty"`
	CurtainPLCName   string `json:"curtain_plc_name,omitempty"`
	CurtainTagName   string `json:"curtain_tag_name,omitempty"`
	CurtainSafeValue *bool  `json:"curtain_safe_value,omitempty"`
	// LoaderWindow is true once a Core loader has held this position's node
	// as a window or a home while the row lived (process_nodes.loader_window,
	// StationService.TakeLoaders marks it). Not on the wire: every node rides
	// the station poll, and only the process list reads it, server side.
	LoaderWindow bool `json:"-"`
	// Derived marks a seat row no person put on a screen: a node a live claim
	// of a live style names as its own or its pair, made a row by the claims'
	// seat derivation (StationService.DeriveSeats, process_nodes.derived). It
	// is a seat to every reader of seats (a landing, a changeover plan, a
	// sequential pair) and absent from every reader of positions (the
	// processes.ListPositions paths). A person's save that names it clears
	// the mark. Not on the wire, as LoaderWindow is not.
	// PIN: TestBoard_AClaimOnlyBackPosition, TestLanding_AtAClaimOnlyPairedNode
	Derived bool `json:"-"`
	// Joined fields
	StationName string `json:"station_name"`
	ProcessName string `json:"process_name"`
}

// NodeInput is the request shape for creating or updating a process
// Node — the persisted Node fields minus the server-controlled
// timestamps and joined columns.
type NodeInput struct {
	ProcessID         int64  `json:"process_id"`
	OperatorStationID *int64 `json:"operator_station_id,omitempty"`
	CoreNodeName      string `json:"core_node_name"`
	Code              string `json:"code"`
	Name              string `json:"name"`
	Sequence          int    `json:"sequence"`
	Enabled           bool   `json:"enabled"`
}

// RuntimeState is the per-process-node runtime row: the active NodeClaim, the
// bin standing at the slot, its live UOP count, and the active and staged
// orders the station's swap-ready answer reads. ActiveBinID is the bin at the
// slot whose count is open: set when a carrier binds, cleared when it leaves,
// and at a produce seat cleared by the RELEASE that ships its count, which
// keeps the cart as ClosedBinID until it leaves. Engine.binAtNode reads it,
// not the order pointer. RemainingUOPCached is the durable local count for
// that bin, not a cache of a Core value: PLC ticks move it
// (Engine.handleCounterDelta), and each stroke reaches Core as the station
// log's draw row.
type RuntimeState struct {
	ID            int64  `json:"id"`
	ProcessNodeID int64  `json:"process_node_id"`
	ActiveClaimID *int64 `json:"active_claim_id,omitempty"`
	ActiveBinID   *int64 `json:"active_bin_id,omitempty"`
	// ActiveBinEpoch mirrors Core's bins.delta_epoch for ActiveBinID: the
	// bound carrier's load generation, which the lineside report carries to
	// Core (LinesideLevelEntry.BinEpoch). Its values come from Core: the
	// answers to the LOAD, CLEAR and count asks, the landing
	// (transit.bin_landed) and the BinEpochRefresh push. For one bin it does
	// not go backward. PIN: TestActiveBinEpoch_NeverGoesBackwardForTheSameBin.
	ActiveBinEpoch int64 `json:"active_bin_epoch"`
	// LinesidePayloadCode is what the carrier standing at this node is. Core
	// sends it on OrderDelivered, off the same bin row as the count and the
	// epoch; the Edge has no bins table to look it up. It is not ActiveClaimID's
	// payload: the claim follows the active style, the requested identity, even
	// when nothing physical moved; this follows the carrier. Empty is either a
	// carrier known to carry nothing or an identity nobody could establish, and
	// LinesidePayloadKnown says which.
	LinesidePayloadCode LinesidePayloadCode `json:"lineside_payload_code,omitempty"`
	// LinesidePayloadKnown is the second state of domain.LinesideCarrier,
	// carried through the write. Without it the column above collapses a known
	// EMPTY carrier and an unreadable one into the same '', and every reader
	// that had to guess fell back to the claim -- the requested identity, which
	// is the read this pair exists to end.
	LinesidePayloadKnown bool `json:"lineside_payload_known"`
	// LinesideSource is the domain.CarrierSource that asserted the identity.
	// Not a ranking: an automatic source is not more trustworthy than a person
	// here. It records which question was answered.
	LinesideSource string `json:"lineside_source,omitempty"`
	// LinesideAt is when the identity was established. UpdatedAt cannot answer
	// it -- every count tick moves UpdatedAt, so an identity recorded once and
	// then ticked for an hour reads as an hour old by that clock and is not.
	LinesideAt         time.Time `json:"lineside_at"`
	RemainingUOPCached int       `json:"remaining_uop_cached"`
	// PendingUOPDelta holds count changes no bound bin took: while no bin was
	// bound at this slot (active_bin_id nil — the pickup→delivery gap), or,
	// on a strict produce seat, beside a bin at its pack. The next tick that
	// finds a bound bin of the held part (PendingUOPPayload) with room
	// applies (current + pending) and resets this to 0, so a swap or
	// message-lag window can't lose or misattribute consumption. On a produce
	// seat it is never more than one pack (engine holdCap; the stroke past it
	// throws it away, HoldStopped). Durable (column) so an Edge restart
	// mid-gap doesn't drop the held count.
	PendingUOPDelta int64 `json:"pending_uop_delta"`
	// PendingUOPPayload is the part of the held ticks. The hold replays only
	// onto a bound carrier of that part; "" replays onto any carrier (holdIsOf).
	// PIN: TestPinR2_HeldTicksAreNotReplayedOntoADifferentPart.
	PendingUOPPayload string `json:"pending_uop_payload,omitempty"`
	// ClosedBinID is the produce cart whose count a RELEASE closed and shipped
	// (processes.Leave.Close) and that has not left the seat: no stroke is
	// charged to it, and the seat reads as empty to every reader of
	// ActiveBinID. Read from the log (stationlog.ClosedCartSQL): the RELEASE's
	// row closes it; the seat's next bind, leave or seat row ends it, and so
	// does a count Core made for it (processes.SetRuntimeClaimCountAndEpoch).
	// Read only in engine carrier_left.go: by the verbs that end it and by the
	// seat repair's view of the seat (seatSawOf). Not on the wire: the board
	// shows the seat as the release left it.
	// PIN: TestProduceRelease_TheSeatKeepsTheClosedCartUntilItLeaves, TestArch_TheClosedCartHasOneReader
	ClosedBinID *int64 `json:"-"`
	// PlacedSeq is the placement stamp of the landing the seat last bound
	// (protocol.BinLanded.PlacedSeq; nil: none yet), which a landing not newer
	// is refused against. Read by the seat repair, which names it in what the
	// seat held (protocol.SeatSaw), so a repair lands only on the stay its ask
	// saw. Not on the wire.
	// PIN: TestRepairLanding_BindsOnlyOverWhatTheAskSaw
	PlacedSeq *int64 `json:"-"`
	// ToldSeq is the seat's told stamp (processes.TellSeats; nil: none yet):
	// the highest placement stamp of a cart word the Edge applied at its node.
	// Read by the seat repair's compare, against the bins copy's stamp
	// (protocol.NodeBinsRow.PlacedSeq). Not on the wire.
	// PIN: TestSeatRepair_AStampAboveTheToldStampIsAsked
	ToldSeq *int64 `json:"-"`
	// HoldStopped: the produce seat threw away a pile that would have passed
	// one pack and sets nothing aside until another cart binds here or a
	// person enters a count. Written with the hold, under the engine's count
	// lock; a Core lifecycle message does not clear it.
	// PIN: TestHoldStopped_WhatLiftsTheStop.
	HoldStopped bool `json:"hold_stopped,omitempty"`
	// AutoReorder is the position's auto-reorder keeper row (keeper_states,
	// domain.KeeperState), read with the runtime row in the same statement:
	// running, or held with who, when and why, and the last restart. Read by
	// AutoReorderHeld for the demand sweep and the station view, and by the
	// idle rule (RestartedAt). The zero value is a keeper with no row: running.
	// Not on the wire: the view sends the decided sentence.
	AutoReorder   KeeperState `json:"-"`
	ActiveOrderID *int64      `json:"active_order_id,omitempty"`
	StagedOrderID *int64      `json:"staged_order_id,omitempty"`
	ActivePull    bool        `json:"active_pull"`
	UpdatedAt     time.Time   `json:"updated_at"`
}

// PartRecorded reports whether the seat records its cart's part: known (a
// source named it), or assumed at the bind (CarrierAssumed). The readers that
// take the cart's part read LinesidePayloadCode when it does; a seat that
// records none falls back to the claim's part.
func (r *RuntimeState) PartRecorded() bool {
	return r.LinesidePayloadKnown || r.LinesideSource == string(CarrierAssumed)
}

// SeatPart is the part of the bin bound at the seat: the part the seat records
// for its cart (PartRecorded), else the claim's part (claimPart); "" when no
// bin is bound. Engine.binAtNode and the station view's bin ratio read it, so
// a seat's draw and its displays take the ratio of the bin's part, not the
// claim's.
func (r *RuntimeState) SeatPart(claimPart string) string {
	if r == nil || r.ActiveBinID == nil {
		return ""
	}
	if !r.PartRecorded() {
		return claimPart
	}
	return string(r.LinesidePayloadCode)
}

// RecordsOtherPart reports whether the seat's bound carrier records a part
// claim c does not take (NodeClaim.Takes): known, a known-empty carrier
// included, or assumed at its bind, so a cart bound under the departing part
// is none of the incoming claim's, before the flip and after it alike. A
// carrier that records no part is taken as the claim's part. It is the
// consume seat's other-part rule, which the count rule's consume arm
// (protocol.Stroke) decides the same of a bound cart: a consume stroke does
// not draw such a cart, and auto-reorder reads none of the claim's part on
// hand there (ClaimPartOnHand).
// PIN: TestPinNoCart_TheOtherPartRuleIsTheStrokes
func (r *RuntimeState) RecordsOtherPart(c *NodeClaim) bool {
	return r != nil && r.ActiveBinID != nil && r.PartRecorded() && !c.Takes(string(r.LinesidePayloadCode))
}

// HoldsAnotherPartsParts reports whether the seat's bound carrier holds parts
// of a part claim c does not take: the seat records it by name as such a part
// (RecordsOtherPart) and counts above 0. An empty carrier holds none: one
// recorded as empty is filled with c's part, and one recorded as another part
// (EmptyOfAnotherPart) is recorded as c's by the produce stroke that fills it.
// It is the production position's other-part rule: auto-reorder asks at once
// for such a position, as for a full one.
// PIN: TestHoldsAnotherPartsParts, TestLevelSweep_AProductionPositionHoldingAnotherPartsParts
func (r *RuntimeState) HoldsAnotherPartsParts(c *NodeClaim) bool {
	return r.RecordsOtherPart(c) && r.LinesidePayloadCode != "" && r.RemainingUOPCached > 0
}

// EmptyOfAnotherPart reports whether the seat's bound carrier is an empty of a
// part claim c does not take: recorded by name as such a part
// (RecordsOtherPart) and counting 0 or below. A produce stroke that puts parts
// into it records it as c's part (CarrierFromStroke), with the charge, so a
// carrier of another part holds that part's parts only if it came with them
// (HoldsAnotherPartsParts, which splits the count with it at 0).
// PIN: TestHoldsAnotherPartsParts, TestProduceStroke_AnEmptyBinOfAnotherPartTakesTheClaimsPart
func (r *RuntimeState) EmptyOfAnotherPart(c *NodeClaim) bool {
	return r.RecordsOtherPart(c) && r.LinesidePayloadCode != "" && r.RemainingUOPCached <= 0
}

// ClaimPartOnHand is how much of claim c's part the seat holds: the count
// auto-reorder decides on (its level and count check) and an ask's episode
// opens at. The seat's count, or 0 where the carrier is another part's: at a
// consume claim, a seat that records another part (RecordsOtherPart); at a
// produce claim, a carrier that holds another part's parts
// (HoldsAnotherPartsParts), as an empty carrier being filled holds the
// claim's. A nil seat holds none.
// PIN: TestClaimPartOnHand
func (r *RuntimeState) ClaimPartOnHand(c *NodeClaim) int {
	if r == nil {
		return 0
	}
	if c != nil && c.Role == protocol.ClaimRoleConsume && r.RecordsOtherPart(c) {
		return 0
	}
	if c != nil && c.Role == protocol.ClaimRoleProduce && r.HoldsAnotherPartsParts(c) {
		return 0
	}
	return r.RemainingUOPCached
}

// NodeClaim is a per-Style binding to a process Node — declares the
// payload, capacity, reorder behaviour, two-robot swap mode, and
// staging conventions. The active NodeClaim drives material orders
// when the Process is running this Style.
type NodeClaim struct {
	ID           int64              `json:"id"`
	StyleID      int64              `json:"style_id"`
	CoreNodeName string             `json:"core_node_name"`
	Role         protocol.ClaimRole `json:"role"`
	SwapMode     protocol.SwapMode  `json:"swap_mode"`
	PayloadCode  string             `json:"payload_code"`
	UOPCapacity  int                `json:"uop_capacity"`
	// PiecesPerCycle is the claim's part's UOP ratio (protocol.UOPRatio): how
	// many of the part one counted cycle of this spot uses, the part's manifest
	// ratio in Core, resolved on every claim read from the catalog copy
	// (capacity.PiecesPerCycleSQL), never stored. 1 when the part is a kit, has
	// no ratio, or is not in the catalog. Read by a consume draw (Engine.seatRatio;
	// a produce spot never draws) and by the floor's tiles, which show a
	// count's UOP with it.
	PiecesPerCycle int `json:"pieces_per_cycle"`
	// ReorderPoint means a level by role, and DemandLevel resolves it: read
	// that method, not this field. On a consume claim it is the Edge's
	// auto-reorder point, "fire at or below", evaluated by the demand sweep
	// (engine/demand_reconciler.go), not the counter tick, so a cell that stops
	// consuming is still re-evaluated; it is not Core's threshold, which is a
	// loader's. On a produce claim it is the count at which the cell asks for
	// its empty when strictly between zero and UOPCapacity, capacity otherwise.
	// A manual_swap (loader or unloader) claim's is not read: the level sweep
	// skips a loader node, whose replenishment is Core's.
	ReorderPoint int  `json:"reorder_point"`
	AutoReorder  bool `json:"auto_reorder"`
	// BelowReorderSince is the falling edge of this claim's level: when
	// remaining UOP first went at or below ReorderPoint; nil is not below. It
	// tells one below-reorder episode from the next, so a demand origin is one
	// per episode, not one per tick. Written on the transition only; nil because
	// "not below" is absent, not a zero time.
	BelowReorderSince   *time.Time `json:"below_reorder_since,omitempty"`
	InboundStaging      string     `json:"inbound_staging"`
	OutboundStaging     string     `json:"outbound_staging"`
	InboundSource       string     `json:"inbound_source"`
	OutboundDestination string     `json:"outbound_destination"`
	// ContainmentDestination is where a bin of this claim's payload goes instead
	// of OutboundDestination while containment is active for it (a quality alert
	// on the payload, or an operator's per-bin quality hold); blank, the divert
	// is inert for this claim. Core resolves it at dispatch against its own
	// containment state; the Edge only configures it.
	ContainmentDestination string `json:"containment_destination"`
	// PartialDestination is where this claim's carrier goes when it leaves the
	// line unfinished — its part set, its count above 0 and below capacity: a
	// node group holds it there to be finished later, an unloader unloads it
	// there. Blank = it goes where a full goes, at its real count. Core judges
	// "unfinished" from its own count at the lift (a strict bin declared full
	// within PackTolerancePct is not) and chooses the drop; the Edge only
	// configures it.
	PartialDestination string `json:"partial_destination"`
	// CurtainRequired is the light-curtain interlock's style tie: whether this
	// style's full-bin releases at this node wait for the node's curtain tag.
	// The bin decides: a departing bin carries the claim that filled it, and
	// that claim's flag, not the node's curtain enable nor the style a
	// changeover is moving to, decides the gate. A part whose exit must not stop
	// the conveyor leaves it off. An empty carrier carries no claim, so an empty
	// placement does not gate.
	CurtainRequired bool `json:"curtain_required"`
	// StrictPack caps this produce claim's bound bin at its pack (UOPCapacity,
	// catalog-resolved): a tick charges the bin only up to the pack and holds
	// the rest on the seat for the next bin of the part, and a count already
	// at or above the pack is never written down. The PLC tick reads it from
	// the claim it matched (NodeClaim.StrictPackApplies). Off, the count is
	// uncapped. A produce setting: flowspec forbids it on consume claims and
	// loader cards. Unrelated to StrictSteadyModes.
	StrictPack bool `json:"strict_pack"`
	// PackTolerancePct is the miscount tolerance on a strict claim, a percent
	// of the pack (0 to MaxPackTolerancePct): a station's RELEASE of a bin
	// counted within it of its pack declares it full at the pack
	// (DeclaresFullAt), and one further short ships its real count and reads
	// RELEASE SHORT (ReleaseShort); 0 always ships the real count. Read only
	// where StrictPackApplies. Edge-only: no Core column, no wire field, not in
	// the flow fingerprint (FlowFingerprintColumns). omitempty: the claim rides
	// every tile of the station's poll, and a zero spends no bytes there.
	PackTolerancePct int `json:"pack_tolerance_pct,omitempty"`
	// HoldLimit is the most parts a strict seat sets aside off the cart, what
	// the line's packer, conveyor or accumulator holds while the cart is full
	// or swapping. Past it the whole pile is thrown away with a hold_dropped
	// (hold_cap) row and the seat holds nothing more until another cart binds
	// or a person counts.
	// 0, or a number at or above the pack, is one pack (HoldCap). Read only
	// where StrictPackApplies. Edge-only: no Core column, no wire field, not in
	// the flow fingerprint.
	// PIN: TestHoldLimit_PastItThePileIsThrownAwayAndTheNextCartStartsClean.
	HoldLimit           int      `json:"hold_limit,omitempty"`
	AllowedPayloadCodes []string `json:"allowed_payload_codes"`
	// KeepStagedNode is the claim's keep-staged node (the spot): the full or
	// the empty for this line comes from it, instead of the inbound source,
	// with one spare kept standing on it. Naming one is what turns keep-staged
	// on, in every swap mode; blank is off. It is the claim's own
	// InboundStaging, the robot waiting under the spare
	// (claimrules.KeptSpotRefused); which other claims may name it is
	// processes.CheckKeepStagedSpots's rule.
	KeepStagedNode string `json:"keep_staged_node"`
	// PairedCoreNode carries two meanings by swap mode, so read the mode first.
	// At a sequential (A/B) cell it is the partner position, the side the line
	// draws from while this one is swapped, a peer; blank, the position is a
	// one-node line. At a press-index cell it is the back press position, a
	// place in a queue. On every other mode the save stores it blank
	// (NodeClaimInput.SavedPair). ValidateNodeClaim refuses the one case wrong
	// under both readings, a pair whose two positions are the same node. See
	// docs/terminology.md, "Paired Position".
	PairedCoreNode string `json:"paired_core_node"`
	// ChangeoverEvacNodes names the cell's nodes whose bins are in the way of a
	// setup and are cleared before people work, by Core node name. It is a set
	// on one claim, not a flag per node, because only a press-index cell's front
	// node has a style_node_claims row (UpsertClaim refuses
	// SwapModePressPosition). Any claim naming several nodes can mark any subset;
	// nothing assumes a press or a count. Empty marks none: nothing is cleared
	// and the cell takes the ordinary choreography. It is the whole answer on
	// every line mode (ToolChangePositions).
	ChangeoverEvacNodes []string `json:"changeover_evac_nodes,omitempty"`
	// ChangeoverCarryoverDisposition is what happens to a marked position's bin
	// when its part carries over, the same payload there in both styles:
	// CarryoverReplace (the default, and what blank reads as) clears it and
	// brings a fresh carrier through staging; CarryoverKeepLineside leaves it;
	// CarryoverOutboundStaging hops it to outbound staging and back. It is not
	// consulted when the payloads differ: that bin has to go.
	// PIN: TestCarryover_DifferingPartIgnoresTheDisposition.
	ChangeoverCarryoverDisposition CarryoverDisposition `json:"changeover_carryover_disposition,omitempty"`
	// ChangeoverPairedStaging is where the paired position's new bin waits
	// during a tool change until Tooling done, the staging node picked on the
	// Tool change setting; blank, it waits at its source. The press's own node's
	// pick is InboundStaging. Read by the tool change's hold (engine
	// toolChangeHoldAt), only on a type with a second position
	// (WorksSecondPosition). Edge-only: no Core column, no wire field.
	ChangeoverPairedStaging string `json:"changeover_paired_staging,omitempty"`
	// RefillBy is which robot brings a press-index claim's back position its
	// replacement carrier (protocol.RefillBy says each): Robot 1
	// (clearing_robot, the default) on its way back from the evacuation,
	// Robot 2 (index_robot) after it indexes the on-deck carrier, or Robot 3
	// (own_robot), a third trip of the cell's own. It is the style's: two
	// styles on one press may differ, and nothing warns. IndexRobotFetches
	// asks it for Robot 2.
	RefillBy protocol.RefillBy `json:"refill_by"`
	// KeyRoute names map points a leg from this claim should pass, in order:
	// SEER's keyRoute, a robot-selection assist, not a route constraint (see
	// docs/rds-api-reference.md). Empty lets SEER auto-pick. A point that does
	// not exist or cannot be reached ends the waybill on issue, so the save
	// refuses one (validateKeyRoute). It is per claim because the reason for
	// one is geometry, which a claim describes.
	KeyRoute []string `json:"key_route,omitempty"`
	// KeyTask is a stored column the Edge does not forward: no order carries it
	// (orders.Manager.lookupRouting returns KeyRoute only), so the fleet
	// auto-picks.
	KeyTask     string `json:"key_task,omitempty"`
	AutoConfirm bool   `json:"auto_confirm"`
	Sequence    int    `json:"sequence"`
	// LinesideSoftThreshold is the per-claim soft cap for the release
	// qty-override prompt. Zero means "off" (default). When >0, the HMI
	// warns — but doesn't block — if the operator enters a qty greater
	// than 2× this value, catching typos before they become stranded
	// inventory.
	LinesideSoftThreshold int `json:"lineside_soft_threshold"`
	// ReuseCompatibleBins is stored, copied and edited with the claim, but no
	// decision reads it: a changeover plans a position keeping its part
	// Unchanged without an opt-in (ChangeoverSituation).
	ReuseCompatibleBins bool `json:"reuse_compatible_bins"`
	// AutoPush opts a consume manual_swap (unloader) claim into push-driven
	// dispatch: when the window frees and a full of an allowed payload is in
	// InboundSource, the Edge asks Core for a U1 full-in itself. The window's own
	// taps and moves read it (CLEAR, PUSH EMPTY, the U2's pickup and landing,
	// through Engine.rePushOwnUnloader and rePushOwnUnloaderIfUncovered), so it
	// keeps a running unloader running and does not start an idle one; the
	// startup sweep (SweepPushUnloaders) pushes once whatever it says. A
	// fork-truck-fed unloader names no inbound source, and offerUnloaderFulls
	// asks nothing for it. A Core-owned loader window takes it from the loader
	// (bin_loaders.auto_push) through Loader.SynthClaim.
	AutoPush bool `json:"auto_push"`
	// PulledDirectly is set by Loader.SynthClaim at a window of a two-stage
	// unloader's stage 2 whose finished carts the process pulls straight off
	// it: the CLEAR there sends the cart nowhere. Never stored on a claim.
	PulledDirectly bool `json:"-"`
	// TakesBare is set by Loader.SynthClaim at a window of a two-stage
	// unloader's stage 2 (Loader.TakesBare): the window acts as an unloader's
	// whatever the role (ActsAsUnloader), and nothing is asked into it. Never
	// stored on a claim.
	TakesBare bool      `json:"-"`
	CreatedAt time.Time `json:"created_at"`

	// ── ATTRIBUTION ────────────────────────────────────────────────────
	// Who wrote this row and from where: the floor's composer writes the same
	// rows the desktop does, so every row says. Server-stamped; a client does
	// not send these. Source is one of the ClaimSource values; an upsert that
	// names none writes admin, the column's default.
	Source string `json:"source"`
	// CalledBy is the session user (admin) or the station (hmi).
	CalledBy string `json:"called_by"`
	// UpdatedAt is set on every upsert; nil on a row no upsert has touched
	// since the column came.
	UpdatedAt *time.Time `json:"updated_at,omitempty"`
	// RetiredAt marks a claim that was deleted while changeover history still
	// pointed at it. The row stays so the history label resolves; list reads
	// skip it; re-adding the same (style, node) claim revives it.
	RetiredAt *time.Time `json:"retired_at,omitempty"`
	// SourcePresetID / SourcePresetVersion are PROVENANCE: which flow preset
	// (and version) this claim was expanded from. Never a drift oracle.
	SourcePresetID      *int64 `json:"source_preset_id,omitempty"`
	SourcePresetVersion *int   `json:"source_preset_version,omitempty"`
}

// Claim sources — the writers a style_node_claims row can name.
const (
	ClaimSourceAdmin     = "admin"     // the desktop claim editor
	ClaimSourceHMI       = "hmi"       // the station's flow composer
	ClaimSourceGenerated = "generated" // the retired Generate variants; old rows only
	ClaimSourceCloned    = "cloned"    // CloneStyle
)

// IsClaimSource reports whether s is one of the four writers.
func IsClaimSource(s string) bool {
	switch s {
	case ClaimSourceAdmin, ClaimSourceHMI, ClaimSourceGenerated, ClaimSourceCloned:
		return true
	}
	return false
}

// SwapModePressPosition marks a per-position claim synthesized from a
// press-index parent: one position of the press treated as its own slot. It
// replaces the parent's two_robot_press_index so the planner routes the claim
// to the per-position builder, and protocol.SwapMode.IsTwoRobot reports false
// for it. It is never persisted: UpsertClaim refuses it (it is not in
// protocol.ConfigurableSwapModes), so a position carrying it lives for one
// changeover. PIN: TestUpsertClaim_RejectsPressPositionSwapMode. It is
// flowspec's constant, aliased: the changeover table there has an arm for it,
// and flowspec cannot import this package.
const SwapModePressPosition = flowspec.SwapModePressPosition

// SynthesizePositionClaim builds a per-position claim from a press-index
// parent: the position's own node name, the press_position marker, and no
// pair, staging, reuse or keep-staged spot (one position makes direct trips);
// everything else is the parent's. It keeps the parent's ID, so a position's
// node task (FromClaimID, ToClaimID) resolves back to the persisted parent row,
// unlike Loader.SynthClaim, whose window has no row and an ID of 0. The planner
// and the station view both derive the claim here, so a fanned-out position
// renders as claimed. PIN: TestBuildView_FannedOutPositionGetsSynthesizedClaim.
func SynthesizePositionClaim(parent *NodeClaim, coreNodeName string) *NodeClaim {
	if parent == nil {
		return nil
	}
	c := *parent
	c.CoreNodeName = coreNodeName
	c.SwapMode = SwapModePressPosition
	c.PairedCoreNode = ""
	c.InboundStaging = ""
	c.OutboundStaging = ""
	// The reuse setting is the press claim's, not one position's.
	c.ReuseCompatibleBins = false
	// One position of a press keeps no spare of its own: the spot is the
	// press claim's, and the press's changeover decides it from that claim.
	c.KeepStagedNode = ""
	return &c
}

// PositionClaimFromParent resolves the claim for a press position that owns
// changeover work but has no style_node_claims row, from the parent claim its
// node task names (FromClaimID, ToClaimID; see SynthesizePositionClaim). The
// station view (StationService) and the per-node changeover actions
// (Engine.positionClaimForTask) read it, so the view renders the position as
// claimed and an action can advance its task, which the cutover gate waits on.
// It returns nil for anything but a back position of a parent that works one:
// a wrong claim is worse than none, since the caller then refuses honestly.
func PositionClaimFromParent(parent *NodeClaim, coreNodeName string) *NodeClaim {
	if parent == nil || coreNodeName == "" {
		return nil
	}
	if !parent.WorksSecondPosition() {
		return nil
	}
	// The position must be one this parent actually names. Any other claimless node
	// holding a task is a different problem and stays claimless. EXTENSIONS ONLY:
	// the front node has its own persisted claim and never needs synthesising.
	if !slices.Contains(parent.ExtensionPositions(), coreNodeName) {
		return nil
	}
	return SynthesizePositionClaim(parent, coreNodeName)
}

// Positions returns every core node this claim's layout occupies, front first:
// its own node, then the position paired behind it, blanks dropped, so a press
// yields two and a single-node cell one. It is the one derivation of that
// question. It is not gated by swap mode: a claim occupies the nodes it names,
// and a sequential claim names its partner too (the save stores a paired name
// only where flowspec allows one, NodeClaimInput.SavedPair). A caller that
// wants only the positions a swap works from asks DependentPositions, which
// carries the mode gate. Nil-safe; nil when there is nothing.
func (c *NodeClaim) Positions() []string {
	if c == nil {
		return nil
	}
	return nonBlank(c.CoreNodeName, c.PairedCoreNode)
}

// ExtensionPositions returns the position behind this claim's own node, the
// paired position, dropped when blank. It is not Positions()[1:]: on a partly
// built claim the front can be blank, and a tail slice would return the paired
// position as the front. The planner's walk of the positions no diff stands on
// (DependentPositions) reads it, since the front is the diff's own node.
func (c *NodeClaim) ExtensionPositions() []string {
	if c == nil {
		return nil
	}
	return nonBlank(c.PairedCoreNode)
}

// IsPressIndex reports whether the claim runs two_robot_press_index: the one
// spelling of the mode gate, for a reader that means the Index type itself
// (docs/changeover-rules.md rule 9, the press pass's policy).
// A reader that means a geometry fact asks it instead (WorksSecondPosition,
// FeedsForward). Nil-safe: a missing claim (a Drop's to-side, an Add's
// from-side) is not one.
func (c *NodeClaim) IsPressIndex() bool {
	return c != nil && c.SwapMode == protocol.SwapModeTwoRobotPressIndex
}

// facts is the claim's swap type's row (flowspec.FactsOf): none for a nil
// claim or a type with no row.
func (c *NodeClaim) facts() flowspec.Facts {
	if c == nil {
		return flowspec.Facts{}
	}
	f, _ := flowspec.FactsOf(c.SwapMode)
	return f
}

// WorksSecondPosition reports whether the claim's one swap works a second line
// position beside its own, its back (flowspec.Facts.SecondPosition). Nil-safe.
func (c *NodeClaim) WorksSecondPosition() bool { return c.facts().SecondPosition }

// FeedsForward reports whether the claim's next bin moves forward to the line
// from its second position (flowspec.Facts.FeedsForward). Nil-safe.
func (c *NodeClaim) FeedsForward() bool { return c.facts().FeedsForward }

// ABPartner is the claim's A/B partner, the other position of a pair the line
// alternates between, or "" when it has none: a type that may name one
// (flowspec.Facts.ABPartner, Sequential) and a partner named. The one spelling
// of "is this an A/B pair". Nil-safe.
func (c *NodeClaim) ABPartner() string {
	if !c.facts().ABPartner {
		return ""
	}
	return c.PairedCoreNode
}

// ParksOldBin reports whether the claim's swap parks the old bin while it
// brings the new one: a type that does (flowspec.Facts.ParksOldBin, the
// 1-Robot Swap) with an outbound staging to park on. Nil-safe.
func (c *NodeClaim) ParksOldBin() bool {
	return c.facts().ParksOldBin && c.OutboundStaging != ""
}

// DependentPositions is the positions this claim's swap depends on, other than
// its own line: the extension positions of a press-index claim, which its
// index leg lifts from and its refill sets down on, and none for every other
// mode. A sequential claim's partner is its own claim's line, in no step this
// claim's swap builds, and on any other mode the save stores no paired name
// (NodeClaimInput.SavedPair), so over stored claims this is Core's FedClaimSQL
// (PIN: TestFedShapeIsTheDependentPositions_ThroughTheSave). It is
// ExtensionPositions behind the mode gate, held to the step builders by a test
// that builds every mode's swap and finds exactly these positions among the
// non-line nodes its steps lift from or set down on.
// PIN: TestDependentPositions_AreTheBuildersNonLinePositions.
func (c *NodeClaim) DependentPositions() []string {
	if !c.WorksSecondPosition() {
		return nil
	}
	return c.ExtensionPositions()
}

// Positions is the input-shape twin of NodeClaim.Positions, the same question
// asked of a claim not stored yet, which is what validation sees. It calls the
// same helper rather than converting: a NodeClaim built from an input would
// invent values the submitter did not send.
func (in NodeClaimInput) Positions() []string {
	return nonBlank(in.CoreNodeName, in.PairedCoreNode)
}

// ToolChangePositions is the positions a tool-change mark may name: every
// position of a press-index cell, and the claim's own node on every other
// mode. A sequential claim's paired name is its partner's line, which the
// partner's own claim marks.
func (c *NodeClaim) ToolChangePositions() []string {
	if c.WorksSecondPosition() {
		return c.Positions()
	}
	if c == nil {
		return nil
	}
	return nonBlank(c.CoreNodeName)
}

// ToolChangePositions is the input-shape twin of NodeClaim.ToolChangePositions,
// for validation.
func (in NodeClaimInput) ToolChangePositions() []string {
	if f, _ := flowspec.FactsOf(in.SwapMode); f.SecondPosition {
		return in.Positions()
	}
	return nonBlank(in.CoreNodeName)
}

// nonBlank collects the non-empty names in order. Both geometry readers and
// their input twin share it so that "blank means this position does not exist"
// is decided once.
func nonBlank(names ...string) []string {
	var out []string
	for _, n := range names {
		if n != "" {
			out = append(out, n)
		}
	}
	return out
}

// AllowedPayloads returns the effective set of payload codes this claim
// accepts: the allowed list when the claim has one, else its payload code
// alone, else nil.
func (c *NodeClaim) AllowedPayloads() []string {
	if len(c.AllowedPayloadCodes) > 0 {
		return c.AllowedPayloadCodes
	}
	if c.PayloadCode != "" {
		return []string{c.PayloadCode}
	}
	return nil
}

// Takes reports whether a carrier of part is the claim's part: its primary or
// an allowed alternate (AllowedPayloads). A nil claim takes none.
func (c *NodeClaim) Takes(part string) bool {
	return c != nil && (part == c.PayloadCode || slices.Contains(c.AllowedPayloads(), part))
}

// IsLoaderNode reports whether this claim describes a forklift-managed
// loader or unloader window rather than a robot-served line cell: the one
// derivation of the loader question, so no other site compares SwapMode with
// manual_swap (PIN: TestLoaderQuestionHasOneDerivationPoint; protocol.SwapMode
// says why a gate does not read a mode name). The claim a Core-owned window is
// synthesized into (Loader.SynthClaim) carries manual_swap, and the board's
// JavaScript reads it off the wire; nothing authors it here, since
// protocol.ConfigurableSwapModes excludes it and the loader sync quarantines a
// stored row (store.DB.QuarantineLoaderClaims). Nil-safe: no claim is no loader.
func (c *NodeClaim) IsLoaderNode() bool {
	return c != nil && c.SwapMode == protocol.SwapModeManualSwap
}

// ActsAsUnloader is Loader.ActsAsUnloader read off a loader window's claim:
// role consume, or a stage-2 window (TakesBare) whatever its role. Nil-safe:
// no claim is no unloader.
func (c *NodeClaim) ActsAsUnloader() bool {
	return c != nil && ActsAsUnloader(LoaderRole(c.Role), c.TakesBare)
}

// DemandLevel is the UOP count this claim is judged against, one number for
// the decision and the record it writes (protocol.ClaimDemandLevel). Consume:
// the reorder point, whose 0 means "does not auto-order", which the callers'
// level <= 0 guards read. Produce: the reorder point only when strictly
// between 0 and capacity (an engineer asking early), else capacity. A produce
// cell cannot opt out of a full bin, so 0 is capacity; a point at or above
// capacity would never ask, so it is capacity too, logged once per claim load
// (store/processes); a capacity of 0 (no catalog row) is no level, since no
// reorder point can stand in for an unknown size. Nil-safe: no claim, no level.
func (c *NodeClaim) DemandLevel() int {
	if c == nil {
		return 0
	}
	return protocol.ClaimDemandLevel(c.Role, c.ReorderPoint, c.UOPCapacity)
}

// ── STRICT PACK: THE CAP, THE TOLERANCE, THE RELEASE ────────────────────────
//
// One decider for a strict claim's numbers, the count rule's
// (protocol.CountSettings, protocol.Release), read through CountSettings. The
// PLC tick's cap (engine strictPackFor), the RELEASE's declaration (engine
// declaredFull) and the tile's label (StationNodeView.ReleaseShort) all read
// it, so the tile should not say RELEASE where the release ships short, nor
// RELEASE SHORT where it declares full.

// MaxPackTolerancePct is the largest miscount tolerance a claim may carry, a
// percent of the pack: the cap stops a typo from booking half-empty bins full.
const MaxPackTolerancePct = 20

// PackToleranceRefusal is the save's sentence for a pack tolerance outside 0
// to MaxPackTolerancePct, or "" when it is in range. One sentence for both
// doors that take one: a claim's save (ValidateNodeClaim) and a recipe
// group's Advanced (ValidateRecipeGroups), which the mint lays on every claim.
func PackToleranceRefusal(pct int) string {
	if pct >= 0 && pct <= MaxPackTolerancePct {
		return ""
	}
	return fmt.Sprintf("Pack tolerance is a percent of the pack from 0 to %d; %d is out of range", MaxPackTolerancePct, pct)
}

// HoldLimitRefusal is the save's sentence for a hold limit below 0, or ""
// when it is 0 or more. A number past the pack is not refused: it holds one
// pack, which is the most a seat ever holds (HoldCap). One sentence for both
// doors that take one, as PackToleranceRefusal.
func HoldLimitRefusal(n int) string {
	if n >= 0 {
		return ""
	}
	return fmt.Sprintf("Most held off the bin is a number of parts, 0 or more; %d is out of range", n)
}

// NegativeCountRefusal is the sentence for a count setting typed below zero:
// the reorder point and the lineside soft threshold, each compared with a
// seat's or a pile's count, so a negative is refused. "" when n is 0 or more.
// PIN: TestValidateNodeClaim_NegativeCountSettings.
func NegativeCountRefusal(label string, n int) string {
	if n >= 0 {
		return ""
	}
	return fmt.Sprintf("%s is a count, 0 or more; %d is out of range", label, n)
}

// StrictPackApplies is the gate for the strict arm: the claim carries
// strict_pack, is a produce claim, and has a pack (UOPCapacity, resolved from
// the catalog on every read). The seat's active_claim_id is not read (it is
// NULL on a seat never through a changeover, a Clear or a Record Count): the
// tick matches the active style's claim, so a bin still bound after a cutover
// is capped at the incoming pack for the ticks that land before it leaves. A
// strict claim with no pack is logged where the claim is read
// (store/processes logStrictPackWithoutPack). The mode is not read: the cap is
// per seat. Nil-safe: no claim, no cap. The rule's own answer
// (protocol.CountSettings.StrictPack).
func (c *NodeClaim) StrictPackApplies() bool {
	return c.CountSettings().StrictPack() > 0
}

// CountSettings is the claim's counting settings as the count rule reads them
// (protocol.Stroke, protocol.Release): the role, the pack (UOPCapacity),
// strict_pack, the hold limit and the pack tolerance. Nil-safe: no claim, the
// zero settings, which cap nothing and declare nothing.
func (c *NodeClaim) CountSettings() protocol.CountSettings {
	if c == nil {
		return protocol.CountSettings{}
	}
	return protocol.CountSettings{Role: c.Role, Pack: c.UOPCapacity, Strict: c.StrictPack, HoldLimit: c.HoldLimit,
		TolerancePct: c.PackTolerancePct}
}

// ConsumeDrawAt is the pieces a consume stroke of step counted cycles takes at
// the ratio of the bin bound at the seat (Engine.seatRatio), which is the
// claim's own unless the bin is another part: step × ratio, a ratio below 1
// counting 1. 8 per cycle draws an 800-piece bin to 0 in 100 cycles. A draw
// bigger than what is left takes the count below 0, as any stroke does.
// PIN: TestConsume_DrawsPiecesPerCycleAtEveryConsumePath.
func (c *NodeClaim) ConsumeDrawAt(step, ratio int) int {
	return step * max(ratio, 1)
}

// CappedPack is the pack the strict arm caps the seat's bound bin at, or 0
// when StrictPackApplies says it does not apply.
func (c *NodeClaim) CappedPack() int {
	return c.CountSettings().StrictPack()
}

// HoldCap is the most the claim's seat may set aside: one pack (UOPCapacity,
// 0 with no pack), or less where the claim is strict and names a HoldLimit
// below the pack (protocol.CountSettings.HoldCap). Nil-safe: no claim, 0. The
// engine's holdCap reads it, so the hold between bins, the sweep and the flip
// carry stop at the number the rule's stroke stops at.
func (c *NodeClaim) HoldCap() int {
	return c.CountSettings().HoldCap()
}

// PackTolerance is the claim's miscount tolerance in parts:
// max(1, floor(pack × pct / 100)), or 0 with no percentage or no strict pack.
// Floor, so it never forgives more than the percent typed; at least one, so a
// percentage on a small pack never silently means none (5% of 10 is 1). 132 at
// 5% is 6, at 10% is 13. The save refuses a percent past MaxPackTolerancePct
// (ValidateNodeClaim). The rule's own answer (protocol.CountSettings.Tolerance).
func (c *NodeClaim) PackTolerance() int {
	return c.CountSettings().Tolerance()
}

// DeclaresFullAt is the pack a station's RELEASE of a bin counted at n
// declares the bin full at, or 0 for none (the counted number ships alone): a
// strict claim, a bin short of its pack (0 < n < pack), a tolerance, and the
// shortfall within it (pack − n ≤ PackTolerance). A count at or above the pack
// should not be declared; it ships as counted. Which doors may declare (a
// station's RELEASE, not a changeover's evac) is the engine's (declaredFull).
// The rule's answer (protocol.Release).
func (c *NodeClaim) DeclaresFullAt(n int) int {
	return protocol.Release(c.CountSettings(), n).DeclaredAt(false)
}

// ReleaseShort says a station's RELEASE of a bin counted at n ships short: a
// strict claim, a bin short of its pack (0 < n < pack), and no declaration
// (DeclaresFullAt is 0) — the bin leaves at its real count and Core judges it
// unfinished. The tile's button reads RELEASE SHORT then, so the operator can
// wait for the pack. The rule's answer (protocol.Release).
func (c *NodeClaim) ReleaseShort(n int) bool {
	return protocol.Release(c.CountSettings(), n).Kind == protocol.ReleaseShort
}

// ReleaseFullAt is the pack a person's RELEASE FULL declares a bin counted at
// n full at, or 0 for none: a strict claim and a bin short of its pack
// (0 < n < pack), however far short. It is the other answer to RELEASE SHORT:
// the person at the line says the cart is full when the count says it is not
// (the count is the PLC's, and a stroke it never counted is not on it). Core
// stamps the pack and keeps the counted number on the stamp's row, so the gap
// is on record. A count at or above the pack should not be declared. The
// rule's answer (protocol.Release).
func (c *NodeClaim) ReleaseFullAt(n int) int {
	return protocol.Release(c.CountSettings(), n).DeclaredAt(true)
}

// Ptr returns a pointer to v. It exists for the absent-means-untouched fields
// on NodeClaimInput below, which cannot be written as &true / &1 inline.
func Ptr[T any](v T) *T { return &v }

// ── CARRY-OVER PARTS ────────────────────────────────────────────────────────

// CarryoverDisposition is what a changeover does with a marked position's bin
// when its part is common to both styles: the position is still marked, since
// the tool change needs the floor space, but its bin is one the cell will
// want back. Which answer is right is a property of the part and the cell,
// not something the planner can derive:
//
//	replace          — the default. The bin goes wherever this cell's
//	                   bins go and a fresh carrier arrives through staging.
//	keep_lineside    — the bin does not move at all. This part does not affect
//	                   the tool change, so the position is simply not marked for
//	                   THIS changeover.
//	outbound_staging — the SAME bin makes a short hop to the cell's outbound
//	                   staging spot, waits out the setup there, and comes back
//	                   on the tooling-done release. Floor space cleared, no
//	                   carrier round-trip through the supermarket.
type CarryoverDisposition string

const (
	// CarryoverReplace is the default and is what blank means.
	CarryoverReplace CarryoverDisposition = "replace"
	// CarryoverKeepLineside leaves the bin on the position.
	CarryoverKeepLineside CarryoverDisposition = "keep_lineside"
	// CarryoverOutboundStaging walks the same bin out and back.
	CarryoverOutboundStaging CarryoverDisposition = "outbound_staging"
)

// CarryoverDispositions is the canonical list, for validation and for the
// editor's control.
func CarryoverDispositions() []CarryoverDisposition {
	return []CarryoverDisposition{CarryoverReplace, CarryoverKeepLineside, CarryoverOutboundStaging}
}

// Valid reports whether d is one this system knows. Blank is valid and means
// replace.
func (d CarryoverDisposition) Valid() bool {
	if d == "" {
		return true
	}
	for _, k := range CarryoverDispositions() {
		if d == k {
			return true
		}
	}
	return false
}

// CarryoverFor is the claim's disposition, normalised: blank reads as replace.
func CarryoverFor(c *NodeClaim) CarryoverDisposition {
	if c == nil || c.ChangeoverCarryoverDisposition == "" {
		return CarryoverReplace
	}
	return c.ChangeoverCarryoverDisposition
}

// PartCarriesOverAtNode reports whether the part on this position is common to both
// styles — the only condition under which a disposition is consulted at all.
//
// BOTH CLAIMS MUST NAME THE POSITION. On a disjoint changeover the incoming style
// runs on different nodes, so the position is being vacated: its bin has to leave
// whatever the part is, there is nowhere to "keep it lineside", and nothing to
// bring it back to. A carry-over question about a position only one style has is
// not a question.
func PartCarriesOverAtNode(from, to *NodeClaim, position string) bool {
	if from == nil || to == nil || position == "" {
		return false
	}
	if from.PayloadCode == "" || from.PayloadCode != to.PayloadCode {
		return false
	}
	return claimOccupies(from, position) && claimOccupies(to, position)
}

// ClearanceTreatment is what this changeover does with one marked position's
// bin. It is the disposition ANSWERED for a position rather than the disposition
// itself: a position whose part does not carry over is cleared however the cell
// configured carry-over, because the question is only about a bin the cell
// keeps.
type ClearanceTreatment string

const (
	// ClearanceClear takes the bin off the position — the default, and what every position
	// whose part is changing gets.
	ClearanceClear ClearanceTreatment = "clear"
	// ClearanceKeep leaves the bin where it is.
	ClearanceKeep ClearanceTreatment = "keep"
	// ClearanceRoundTrip walks the same bin to outbound staging and back.
	ClearanceRoundTrip ClearanceTreatment = "round_trip"
)

// ClearanceTreatmentAtNode decides one marked position's treatment from the cell's carry-over
// disposition and whether that position's part actually carries over.
func ClearanceTreatmentAtNode(from, to *NodeClaim, position string) ClearanceTreatment {
	if !PartCarriesOverAtNode(from, to, position) {
		return ClearanceClear
	}
	switch CarryoverFor(from) {
	case CarryoverKeepLineside:
		return ClearanceKeep
	case CarryoverOutboundStaging:
		// With nowhere to park it, clear: the save refuses this combination
		// (TestValidateNodeClaim_OutboundStagingCarryoverNeedsAStagingNode),
		// and clearing frees the floor space either way.
		if from == nil || from.OutboundStaging == "" {
			return ClearanceClear
		}
		return ClearanceRoundTrip
	default:
		return ClearanceClear
	}
}

// ToolingClearanceApplies reports whether a marked press clears anything in
// this changeover: one marked position whose bin is not kept is enough. A
// press whose every marked position keeps its part lineside moves no bin, which
// is what the diff already answers for an unmarked position with a common part,
// so the marked-position arm stands down rather than plan an evacuation.
func ToolingClearanceApplies(from, to *NodeClaim) bool {
	if !StagedToolingChangeover(from) {
		return false
	}
	for _, position := range MarkedEvacNodes(from) {
		if ClearanceTreatmentAtNode(from, to, position) != ClearanceKeep {
			return true
		}
	}
	return false
}

// claimOccupies reports whether this claim's layout occupies the named core
// node: its own, or the position paired behind it (Positions).
func claimOccupies(c *NodeClaim, coreNode string) bool {
	return coreNode != "" && slices.Contains(c.Positions(), coreNode)
}

// MarkedEvacNodes is every node this claim marks for changeover clearance, in
// the order the operator selected them. The marks name nodes, as the plan,
// the tasks and the orders are keyed, so a re-pairing does not move a mark onto
// another node: the save refuses a marked node the claim does not occupy
// (PIN: TestValidateNodeClaim_MarkedNodeNotOnThisClaimIsRefused). A mark the
// layout no longer holds is dropped here, so a stale row plans only the
// evacuations it can do.
func MarkedEvacNodes(c *NodeClaim) []string {
	if c == nil {
		return nil
	}
	var out []string
	for _, node := range c.ChangeoverEvacNodes {
		if slices.Contains(c.ToolChangePositions(), node) {
			out = append(out, node)
		}
	}
	return out
}

// StagedToolingChangeover reports whether this OUTGOING claim puts its cell
// into a tool change: it marks at least one of its positions as one that must
// be clear. Any line mode a robot serves (ToolChangePositions); the save
// refuses marks on a loader card. The outgoing claim owns the answer: the bins
// in the way of the tool change were placed by the outgoing setup, and the
// incoming style has placed nothing yet.
func StagedToolingChangeover(from *NodeClaim) bool {
	return len(MarkedEvacNodes(from)) > 0
}

// MarksNode reports whether this claim marks node as a position its tool
// change must clear (MarkedEvacNodes).
func MarksNode(c *NodeClaim, node string) bool {
	return node != "" && slices.Contains(MarkedEvacNodes(c), node)
}

// OptValue reads an absent-means-untouched field as the value its caller
// expressed, or the zero value when the caller said nothing.
//
// For VALIDATION and for reading intent. Writers must not use it: the whole
// point of the pointer is that "said nothing" and "said empty" are different
// instructions to updateClaim, and this collapses them.
func OptValue[T any](p *T) T {
	var zero T
	if p == nil {
		return zero
	}
	return *p
}

// NodeClaimInput is the request shape for creating or updating a
// NodeClaim — the persisted NodeClaim fields minus ID and CreatedAt.
type NodeClaimInput struct {
	StyleID      int64              `json:"style_id"`
	CoreNodeName string             `json:"core_node_name"`
	Role         protocol.ClaimRole `json:"role"`
	SwapMode     protocol.SwapMode  `json:"swap_mode"`
	PayloadCode  string             `json:"payload_code"`
	// UOPCapacity is not a write: the store does not write the column, the
	// value is resolved from the payload catalog on every read, and Expand and
	// InputFromClaim do not echo it. The engine tests' seed seam
	// (seedClaimCapacity) writes it into the catalog. No handler decodes this
	// shape.
	UOPCapacity         int    `json:"uop_capacity"`
	ReorderPoint        int    `json:"reorder_point"`
	InboundStaging      string `json:"inbound_staging"`
	OutboundStaging     string `json:"outbound_staging"`
	InboundSource       string `json:"inbound_source"`
	OutboundDestination string `json:"outbound_destination"`
	// ContainmentDestination mirrors NodeClaim's field: where a contained
	// payload's bins divert instead of OutboundDestination. Editor-owned
	// value type (the editor always renders the control), blank = inert.
	ContainmentDestination string `json:"containment_destination"`
	// PartialDestination mirrors NodeClaim's field: where an unfinished carrier
	// of this claim goes (a node group holds it, an unloader unloads it). Blank
	// = where a full goes.
	PartialDestination string `json:"partial_destination"`
	// CurtainRequired is the input side of the light-curtain style tie
	// (NodeClaim's field carries the rule): whether this style's full-bin
	// releases at this node wait for the curtain tag. Editor-owned bool.
	CurtainRequired bool `json:"curtain_required"`
	// StrictPack mirrors NodeClaim's field: the bound bin is charged only up
	// to its pack. An unconditional column, carried from the prior claim by
	// Expand and echoed by InputFromClaim like AutoPush.
	StrictPack bool `json:"strict_pack"`
	// PackTolerancePct mirrors NodeClaim's field: a strict claim's miscount
	// tolerance, a percent of the pack. Unconditional, carried and echoed as
	// StrictPack is; ValidateNodeClaim refuses one outside 0 to
	// MaxPackTolerancePct.
	PackTolerancePct int `json:"pack_tolerance_pct"`
	// HoldLimit mirrors NodeClaim's field: the most a strict seat sets aside
	// off the cart, 0 for one pack. Unconditional, carried and echoed as
	// StrictPack is; ValidateNodeClaim refuses one below 0.
	HoldLimit           int      `json:"hold_limit"`
	AllowedPayloadCodes []string `json:"allowed_payload_codes"`
	PairedCoreNode      string   `json:"paired_core_node"`
	// The six pointer fields from here are absent-means-untouched (the
	// contract block below; the same-named NodeClaim fields say what each
	// means): a writer that reads a claim and re-sends a subset leaves the rest
	// as stored. PIN: TestUpsertStyleNodeClaim_EditorSaveIsANoOp.
	ChangeoverEvacNodes *[]string `json:"changeover_evac_nodes,omitempty"`
	// ChangeoverCarryoverDisposition follows the same contract: nil leaves the
	// stored answer alone.
	ChangeoverCarryoverDisposition *CarryoverDisposition `json:"changeover_carryover_disposition,omitempty"`
	// ChangeoverPairedStaging follows the same contract: nil leaves the
	// stored pick alone (NodeClaim.ChangeoverPairedStaging).
	ChangeoverPairedStaging *string            `json:"changeover_paired_staging,omitempty"`
	RefillBy                *protocol.RefillBy `json:"refill_by,omitempty"`
	KeyRoute                *[]string          `json:"key_route,omitempty"`
	KeyTask                 *string            `json:"key_task,omitempty"`
	AutoConfirm             bool               `json:"auto_confirm"`
	LinesideSoftThreshold   int                `json:"lineside_soft_threshold"`
	ReuseCompatibleBins     bool               `json:"reuse_compatible_bins"`
	AutoPush                bool               `json:"auto_push"`
	// ── ABSENT MEANS LEAVE UNTOUCHED ────────────────────────────────────
	//
	// Columns no single writer owns. updateClaim writes every column it is
	// given, and a value type cannot say "no opinion", so these are pointers:
	// nil means the writer is not speaking about the column. On INSERT they take
	// their defaults (sequence the next free, flags off).
	// PIN: TestUpsertStyleNodeClaim_EditorSaveIsANoOp,
	// TestUpsertStyleNodeClaim_InsertDefaultsForAbsentOptionals.
	AutoReorder    *bool   `json:"auto_reorder,omitempty"`
	KeepStagedNode *string `json:"keep_staged_node,omitempty"`
	Sequence       *int    `json:"sequence,omitempty"`

	// ── ATTRIBUTION: SERVER-STAMPED, NEVER DECODED FROM A BODY ─────────
	// json:"-" on all four: a client cannot set them, whatever it sends. The
	// handler that owns the write stamps Source and CalledBy after decoding
	// (the admin editor: 'admin' + session user; the station: 'hmi' + station).
	// An empty Source is written as admin.
	//
	// SourcePresetID / SourcePresetVersion follow the absent-means-untouched
	// contract of the pointer fields above: nil leaves stored provenance alone.
	Source              string `json:"-"`
	CalledBy            string `json:"-"`
	SourcePresetID      *int64 `json:"-"`
	SourcePresetVersion *int   `json:"-"`
}

// IsLoaderNode reports whether the claim being submitted describes a
// forklift-managed loader/unloader window. The input-shape twin of
// NodeClaim.IsLoaderNode — same question, asked of a claim that is not stored
// yet, which is what validation and upsert see.
//
// It is a second derivation rather than a conversion because the two types are
// genuinely different shapes: the input carries optional pointer fields for
// absent-means-untouched, and building a NodeClaim from one just to ask this
// would invent values the submitter did not send.
func (in NodeClaimInput) IsLoaderNode() bool {
	return in.SwapMode == protocol.SwapModeManualSwap
}

// NodeTaskInput is the input shape for creating a per-node changeover
// task. Used by the changeover-orchestration code internally; not
// directly exposed to handler request bodies but lives here so the
// service contract is persistence-free.
type NodeTaskInput struct {
	ProcessID    int64  // used for auto-creating process node
	CoreNodeName string // matched against existing nodes or used for auto-create
	FromClaimID  *int64
	ToClaimID    *int64
	Situation    string
	State        string
}

// ParticipantRole distinguishes the two kinds of node a changeover touches.
// Two values: a participant answers "is this node part of the changeover",
// not "what work happens there", which the task row already holds.
const (
	// ParticipantRoleTask — the node owns a changeover_node_task: there is
	// releasable work here and the operator can act on it.
	ParticipantRoleTask = "task"
	// ParticipantRoleIndexedOver — the node is physically traversed by the
	// changeover (a press-index extension position) but mints NO order and
	// owns NO task. It exists so intake gating can refuse robot traffic to a
	// position an index motion is about to place a bin on. Giving these a task
	// instead would create a phantom with no reachable terminal state.
	ParticipantRoleIndexedOver = "indexed_over"
)

// ParticipantInput is the input shape for one changeover participant, written
// in the same transaction as the node tasks.
//
// NO ORDER POINTERS, by construction. A participant is a membership fact, not a
// unit of work; the no-phantom-orders rule is expressed here as absent columns
// rather than as a convention someone has to remember.
type ParticipantInput struct {
	CoreNodeName string
	Role         string
	// OwningTaskCoreNode is the task-role node this participant hangs off —
	// for an indexed_over position, the press it extends. Empty for task-role
	// participants (they own themselves). Resolved to owning_task_id at write
	// time, once the task rows exist and have ids.
	OwningTaskCoreNode string
}

// Participant is a persisted changeover participant row.
type Participant struct {
	ID                  int64
	ProcessChangeoverID int64
	CoreNodeName        string
	// ProcessNodeID is nullable: a press-index extension position may have no
	// process_nodes row at all, and the whole point of keying this table by
	// name is that such a position stays representable and REPORTABLE rather
	// than being silently dropped at write time.
	ProcessNodeID *int64
	Role          string
	OwningTaskID  *int64
	UpdatedAt     time.Time
}

// ProcessCounterEdit is the Settings save's counter and part-identity fields
// (engine.EditProcessCounter). Zero values are "no counter" and "derive the
// identity tag from the counter".
type ProcessCounterEdit struct {
	PLCName         string
	TagName         string
	Enabled         bool
	IdentityTagName string
	IdentityNone    bool
}

// IndexRobotFetches reports whether the index robot (Robot 2) fetches this
// press's replacement carrier, rather than the clearing robot (Robot 1, the
// default and a blank).
func (c *NodeClaim) IndexRobotFetches() bool {
	return c != nil && c.RefillBy.OrDefault() == protocol.RefillByIndexRobot
}
