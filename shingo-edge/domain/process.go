package domain

import (
	"fmt"
	"slices"
	"time"

	"shingo/protocol"
	"shingoedge/domain/flowspec"
)

// Process is one production process at the edge — typically a line or
// cell that runs styles in sequence. Holds the style pointers the
// changeover flow and the derived state words read (active + target),
// and the optional counter binding (PLC + tag) for automatic UOP
// tracking.
//
// production_state WAS a column here and is gone (migration v16): the
// words on the screens ("Running <style>", "Changing over") derive from
// active_style_id + target_style_id, which the changeover flow already
// writes, so the stored word could only ever fall out of step with the
// pointers it duplicated.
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
	// PLC-driven cutover (the Changeover_Active subscription) was REMOVED.
	// It read a tag that was never wired at any plant, so the feature could
	// not fire — and its opt-in flag actively HID the operator station's
	// CUTOVER button (operator-render.js), which would have stranded a
	// changeover with neither an automatic nor a manual way to complete it.
	// CATID auto-arm below is the mechanism that replaced it. Its column,
	// processes.auto_cutover_enabled, is dropped by the versioned chain (v42).
	//
	// ChangeoverAutoArm controls the PLC CATID auto-arm behavior for this
	// process, a 3-value mode (auto | prompt | off):
	//   "auto"   — on a STABLE, confirmed CATID change that has left the ACTIVE
	//              style's part set, automatically CUT OVER a changeover that is
	//              already in progress (past its gate once a stroke on the
	//              incoming part is counted); with none open, SWITCH the style
	//              when a counted part is one other style's by a person's pin.
	//              The default everywhere. Not inert where no style is pinned:
	//              styles take their parts' catalog CATIDs, so a plant with a
	//              synced catalog has sets to act on.
	//
	//              IT NEVER STARTS ONE. Starting a changeover dispatches robots
	//              and nothing at that seam knows whether the material exists
	//              (plc_catid_monitor.go). The problem the feature exists for is
	//              the other end — an operator starts the changeover, the
	//              material moves, and nobody presses CUTOVER, so the press
	//              stamps the new part while shingo keeps attributing it to the
	//              old style for hours.
	//   "prompt" — only PROMPT the operator to start the changeover (the round-2
	//              behavior, raiseCATIDChangePrompt); never auto-start.
	//   "off"    — neither arm nor prompt; silent.
	// Empty/unknown persisted values read as "auto" via NormalizeChangeoverAutoArm.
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
}

// Changeover auto-arm modes for Process.ChangeoverAutoArm.
const (
	// ChangeoverAutoArmAuto auto-CUTS-OVER a changeover already in progress, on a
	// stable CATID change that has left the active style, and with none open
	// switches to a style a counted part is pinned to. It never starts one.
	// The global default.
	ChangeoverAutoArmAuto = "auto"
	// ChangeoverAutoArmPrompt only prompts the operator (round-2 behavior).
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
	// ExpectedCATID is the PLC part-identity value (WarLink CATID_01) that
	// this style's physical part stamps on the press. Empty = unconfigured,
	// which leaves the A5 CATID guard INERT for this style (never blocks on an
	// empty expected value). When set, the guard blocks outgoing-style relief
	// whenever the press's live CATID_01 diverges from this value — the
	// ground-truth "is the right part physically on the press" check
	// (Hopkinsville 2026-07-23).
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
	// The FG light-curtain release interlock, per node. A light curtain
	// stands at a pickup location and an operator button mutes it through a
	// BOOL PLC tag. With the interlock on, a release that sends a robot in
	// here is only allowed when CurtainTagName on CurtainPLCName reads
	// CurtainSafeValue, checked by a direct WarLink read at the click
	// (engine/release_load.go, fail-closed on any read trouble).
	//
	// Per node rather than per process because one tag per process cannot
	// describe a cell with several screens: a combined signal either holds
	// every robot until every screen is muted, or lets one in past a live
	// screen because another is bypassed.
	//
	// CurtainSafeValue is nil until someone chooses it. Which of the tag's two
	// values means "released" is a site fact (it is FALSE at the plant that
	// first wired one), and a default would invert the gate wherever the
	// guess is wrong, so an enabled interlock with no polarity refuses to
	// save and, if one exists anyway, refuses every release.
	//
	// omitempty because every node rides the station poll: an uncurtained
	// node costs the payload nothing, and an absent curtain_safe_value reads
	// as "not chosen", the same as null.
	CurtainEnabled   bool   `json:"curtain_enabled,omitempty"`
	CurtainPLCName   string `json:"curtain_plc_name,omitempty"`
	CurtainTagName   string `json:"curtain_tag_name,omitempty"`
	CurtainSafeValue *bool  `json:"curtain_safe_value,omitempty"`
	// LoaderWindow is true once a Core loader has held this position's node
	// as a window or a home while the row lived (process_nodes.loader_window,
	// StationService.TakeLoaders marks it). Not on the wire: every node rides
	// the station poll, and only the process list reads it, server side.
	LoaderWindow bool `json:"-"`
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

// RuntimeState is the per-process-node runtime row. Tracks the active
// NodeClaim (which Style is running here), the bin physically present
// at the slot, the live UOP count, and which Order rows are active or
// staged for the node's two-robot flow. Active/StagedOrderID are the
// linchpin of the swap-ready computation surfaced in the operator HMI.
//
// ActiveBinID is the canonical "what bin is physically at this slot"
// pointer. Set when a delivery completes (the new bin lands), cleared
// when the bin is picked up. Edge writes UOP changes against this bin
// directly via the inventory delta path; binAtNode reads from this
// field, not from the order pointer.
//
// RemainingUOPCached is the DURABLE LOCAL COUNT for the bin at this node,
// not a cache of a Core value — the name is residue. PLC ticks move it (a
// consume tick takes from it, a produce tick adds to it; wiring_counter_delta.go
// handleCounterDelta), deltas ship to Core, and nothing heals back: a delta
// Core refuses is recorded at Core (the payload_mismatch_dropped / stale_epoch_dropped ledger
// rows), not corrected here. This said "write-through
// cache" while contradicting itself two lines later, and
// wiring_counter_delta.go says the opposite outright. A write-through cache is
// by definition backed by an authority that can overwrite it; since the
// bin-ownership flip there is no such authority for an at-node bin.
type RuntimeState struct {
	ID            int64  `json:"id"`
	ProcessNodeID int64  `json:"process_node_id"`
	ActiveClaimID *int64 `json:"active_claim_id,omitempty"`
	ActiveBinID   *int64 `json:"active_bin_id,omitempty"`
	// ActiveBinEpoch mirrors Core's bins.delta_epoch for ActiveBinID.
	// Edge stamps every outgoing BinUOPDelta with this value so Core's
	// epoch-aware dedup accepts the delta against the right load
	// generation. Persists across Edge restarts via the column on
	// process_node_runtime_states.
	//
	// THREE WRITERS: Core's answers to the LOAD,
	// CLEAR and count asks, Core's landing (transit.bin_landed, which a
	// changeover cancel's reseat asks Core to re-announce), and Core's
	// BinEpochRefresh push. The bins table carries a carrier's epoch for
	// decisions; it is not a writer of this field.
	ActiveBinEpoch int64 `json:"active_bin_epoch"`
	// LinesidePayloadCode is what the carrier standing at this node actually
	// is. Core sends it on OrderDelivered, read off the same bin row as the
	// count and the epoch; this side has no bins table and cannot look it up.
	//
	// IT IS NOT ActiveClaimID's PAYLOAD, and that difference is the point.
	// ActiveClaimID is written mostly from the process's active style — the
	// REQUESTED identity — so it follows a changeover even when nothing
	// physical moved. This follows the carrier.
	//
	// Empty means one of two things and LinesidePayloadKnown says which:
	// a carrier known to be carrying nothing, or an identity nobody could
	// establish. Do not read emptiness as an answer.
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
	// onto a bound carrier of that part (Lane H R2, DECISIONS D12); "" is a
	// hold from before the column, which replays onto any carrier as before.
	PendingUOPPayload string `json:"pending_uop_payload,omitempty"`
	// ReleasedEmpty: the bound carrier was released as empty and is not
	// charged afterwards (Lane H R3, D12). Meaningful only while it is bound;
	// cleared when it leaves or another carrier binds.
	ReleasedEmpty bool `json:"released_empty,omitempty"`
	// HoldStopped: the produce seat threw away a pile that would have passed
	// one pack (D2) and sets nothing aside until another cart binds here or a
	// person enters a count (D3, U1). Written with the hold, under the engine's
	// count lock; a Core lifecycle message never clears it.
	HoldStopped bool `json:"hold_stopped,omitempty"`
	// ReorderHold, ReorderHoldAt and ReorderHoldNote are the position's
	// auto-reorder hold (reorder_hold.go): its kind, when it was set (the
	// engine's clock; zero when never), and who or what set it, in the words
	// the board shows. Written only by store/processes.HoldReorder, whose WHERE
	// refuses a kind ranked below the one held; read by AutoReorderHeld for the
	// demand sweep and the station view. Not on the wire: the view sends the
	// decided sentence (StationNodeView.AutoReorderNote).
	ReorderHold     ReorderHold `json:"-"`
	ReorderHoldAt   time.Time   `json:"-"`
	ReorderHoldNote string      `json:"-"`
	// ReorderGoAt is the position's last go (the engine's clock; zero when
	// never): a REQUEST, or Processes turning the claim's auto-reorder on.
	// Written by store/processes.GoReorder, the statement that also clears a
	// pause or an off.
	ReorderGoAt   time.Time `json:"-"`
	ActiveOrderID *int64    `json:"active_order_id,omitempty"`
	StagedOrderID *int64    `json:"staged_order_id,omitempty"`
	ActivePull    bool      `json:"active_pull"`
	UpdatedAt     time.Time `json:"updated_at"`
}

// PartRecorded reports whether the seat records its cart's part: known (a
// source named it), or assumed at the bind (CarrierAssumed, decision 57). The
// readers that take the cart's part read LinesidePayloadCode when it does; a
// seat that records none falls back to the claim's part, as before.
func (r *RuntimeState) PartRecorded() bool {
	return r.LinesidePayloadKnown || r.LinesideSource == string(CarrierAssumed)
}

// SeatPart is the part of the bin bound at the seat: the part the seat records
// for its cart (PartRecorded), else the claim's part (claimPart); "" when no
// bin is bound. The one statement of the rule binAtNode and the station view's
// bin ratio read (owner, 2026-11-19: a seat's draw and its displays take the
// ratio of the bin's part, not the claim's).
func (r *RuntimeState) SeatPart(claimPart string) string {
	if r == nil || r.ActiveBinID == nil {
		return ""
	}
	if !r.PartRecorded() {
		return claimPart
	}
	return string(r.LinesidePayloadCode)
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
	// no ratio, or is not in the catalog. Two readers: a consume draw
	// (ConsumeDraw; a produce spot never draws) and the floor's tiles, which
	// read pieces_per_cycle to show a count's UOP.
	PiecesPerCycle int `json:"pieces_per_cycle"`
	// ReorderPoint has role-dependent semantics, and DemandLevel below is
	// the one place that resolves them. Read that method, not this field,
	// for any "what level does this claim act on" question.
	//
	// Consume-role claim: the reorder point for the Edge's auto-reorder,
	// "fire at or below" (≤). Not Core's threshold, which is a loader's and
	// which the Edge does not hold. The level is evaluated by the sweep in
	// engine/demand_reconciler.go — NOT by the counter tick. The tick's
	// level blocks were removed when the sweep took the decision over, so
	// a cell that stops consuming still has its level re-evaluated.
	//
	// Produce-role claim: the count at which the cell asks for its empty,
	// honoured when it is strictly between zero and UOPCapacity; capacity
	// is the level otherwise. See DemandLevel for each case.
	//
	// manual_swap claim of either role (bin loader/unloader): NOT READ.
	// Loader replenishment is Core-owned — operator push or Core's UOP
	// threshold — and no bin-count floor survives. The level sweep skips a loader
	// node before it reads any level, so setting this on a loader claim
	// does nothing.
	ReorderPoint int  `json:"reorder_point"`
	AutoReorder  bool `json:"auto_reorder"`
	// BelowReorderSince is the FALLING EDGE of this claim's level: when
	// remaining UOP first went at-or-below ReorderPoint. Nil means not below.
	//
	// It is what turns a LEVEL into an EDGE. Without it the predicate can only
	// answer "is it below right now", which cannot tell one below-reorder-point
	// episode from the next — so an origin minted from it would be a fresh
	// "demand" per tick, i.e. an id per ORDER, which is the paperwork-counting
	// failure the demand grain exists to avoid.
	//
	// Written through ON TRANSITION ONLY; the level is read on every consume
	// tick. Nullable because "not below" is genuinely absent, not a zero time.
	BelowReorderSince   *time.Time `json:"below_reorder_since,omitempty"`
	InboundStaging      string     `json:"inbound_staging"`
	OutboundStaging     string     `json:"outbound_staging"`
	InboundSource       string     `json:"inbound_source"`
	OutboundDestination string     `json:"outbound_destination"`
	// ContainmentDestination is where a bin of this claim's payload goes when
	// containment is active for it (quality alert on the payload, or an
	// operator's per-bin quality hold) INSTEAD of OutboundDestination. Blank =
	// no containment route = the divert is inert for this claim. Resolved
	// Core-side at dispatch against Core's containment state; the Edge
	// configures it and never enforces it.
	ContainmentDestination string `json:"containment_destination"`
	// PartialDestination is where this claim's carrier goes when it leaves the
	// line unfinished — its part set, its count above 0 and below capacity: a
	// node group holds it there to be finished later, an unloader unloads it
	// there. Blank = it goes where a full goes, at its real count. Core judges
	// "unfinished" from its own count at the lift (a strict bin declared full
	// within PackTolerancePct is not) and chooses the drop; the Edge configures
	// it and never enforces it.
	PartialDestination string `json:"partial_destination"`
	// CurtainRequired is the light-curtain interlock's style tie: whether THIS
	// style's full-bin releases at THIS node wait for the node's curtain tag.
	// The claim is the (style, node) pair, and the plant's rule is THE BIN
	// DICTATES: a departing bin carries the claim that filled it, and that
	// claim's flag - not the node's curtain enable, not the style the line is
	// becoming during a changeover - decides the gate. A part whose exit must
	// not stop the conveyor leaves the flag off and its releases cross a
	// curtained node without asking it. An empty carrier carries no claim, so
	// empty placements never gate.
	CurtainRequired bool `json:"curtain_required"`
	// StrictPack caps this produce claim's bound bin at its pack (UOPCapacity,
	// catalog-resolved): a tick charges the bin only up to the pack and holds
	// the rest on the seat for the next bin of the part, and a count already
	// at or above the pack is never written down. The PLC tick reads it from
	// the claim it matched (NodeClaim.StrictPackApplies). Off by default, which
	// is today's uncapped count. A produce setting: flowspec forbids it on
	// consume claims and loader cards. Unrelated to StrictSteadyModes.
	StrictPack bool `json:"strict_pack"`
	// PackTolerancePct is the plant's miscount tolerance on a strict claim, a
	// percent of the pack (0 to MaxPackTolerancePct): a station's RELEASE of a
	// bin counted within PackTolerance of its pack declares it full at the
	// pack (DeclaresFullAt), and one further short ships its real count and
	// reads RELEASE SHORT on the tile (ReleaseShort). 0 is no tolerance: the
	// real count always ships. Read only where StrictPackApplies; with strict
	// pack off it has no reader. Edge-only: no Core column, no wire field. NOT
	// in the flow fingerprint: it changes what a release books, not a tick or
	// a plan (store/processes fingerprintExclusions). omitempty: the claim
	// rides every tile of the station's poll (active_claim, target_claim), and
	// a claim with no tolerance, every claim today, spends no bytes on it.
	PackTolerancePct int `json:"pack_tolerance_pct,omitempty"`
	// HoldLimit is the most parts a strict seat sets aside off the cart: what
	// the line's packer, conveyor or accumulator holds while the cart is full
	// or swapping, set by an engineer who has looked at it. Past it the whole
	// pile is thrown away with a hold_dropped (hold_cap) row and the seat
	// holds nothing more until another cart binds or a person counts. 0 is one
	// pack, the limit before the setting; a number at or above the pack is one
	// pack too (HoldCap). Read only where StrictPackApplies. Edge-only: no Core
	// column, no wire field, not in the flow fingerprint. SPR ALN_011
	// 2026-11-19: each cart's wait made a pile of 117 to 119 that the next
	// cart took at once, so its count read 132 a few minutes after the swap.
	HoldLimit           int      `json:"hold_limit,omitempty"`
	AllowedPayloadCodes []string `json:"allowed_payload_codes"`
	// KeepStagedNode is the claim's keep-staged node (the spot): one more node
	// the full or the empty for this line comes from, instead of the inbound
	// source, with one spare kept standing on it. Naming one is what turns
	// keep-staged on, in every swap mode; blank is off. It may be the same node
	// as InboundStaging (the robot waits under the spare) and is otherwise a
	// node no other claim names (processes.CheckKeepStagedSpots).
	KeepStagedNode string `json:"keep_staged_node"`
	// PairedCoreNode is ONE FIELD CARRYING TWO MEANINGS, and which one you are
	// reading depends entirely on the swap mode:
	//
	//   - at a sequential (A/B) cell it is the PARTNER POSITION — the side the
	//     line draws from while this one is swapped, and vice versa after a
	//     cutover. The two are peers; neither is "behind" the other. Blank,
	//     the position is a one-node line (final brief 2b).
	//   - at a press-index cell it is the BACK PRESS POSITION — a place in a
	//     queue, not a peer.
	//
	// Nothing in the name says which, so read the mode before reading the
	// field. claim_validation.go refuses the one case that is wrong under both
	// readings — a pair whose two positions are the same node — but every other
	// site carries the overload silently. See docs/terminology.md. On every
	// other mode the save stores it blank (NodeClaimInput.SavedPair).
	PairedCoreNode string `json:"paired_core_node"`
	// ChangeoverEvacNodes names which of this cell's NODES hold bins that are in
	// the way of a setup and must therefore be cleared before the humans can
	// work. Core node names — the same names the claim's own layout fields use.
	//
	// A SET ON ONE CLAIM, not a flag per node, because an index-paired node has
	// no style_node_claims row to carry one: only the front node of a press-index
	// cell is a row, and UpsertClaim rejects SwapModePressPosition outright so
	// per-node rows cannot be created. That is a schema fact, and it is the only
	// reason this is a list rather than a boolean — it is NOT a reason to invent
	// a vocabulary of positions, which is what an earlier round did.
	//
	// GENERAL BY CONSTRUCTION. A press is the first cell implemented this way,
	// not the only one it can describe: any cell whose claim names several nodes
	// can mark any subset of them. Nothing here counts to three or assumes an
	// index.
	//
	// Empty is the standing default and means what it has always meant: no node
	// is marked, so nothing is cleared for a setup and the cell takes the
	// ordinary choreography. Unmarked nodes stay put. It is the whole answer on
	// every line mode (ToolChangePositions).
	ChangeoverEvacNodes []string `json:"changeover_evac_nodes,omitempty"`
	// ChangeoverCarryoverDisposition decides what happens to a marked position's
	// bin when its part CARRIES OVER — the same payload on that position in both
	// styles.
	//
	// The default clears it like any other marked position and brings a fresh
	// carrier back through staging, which round-trips a bin the cell is about
	// to want again. For a part that does not have to move for the setup, that
	// is waste; for one that only has to be out of the way, a short hop is
	// enough. So: CarryoverReplace (default), CarryoverKeepLineside,
	// CarryoverOutboundStaging.
	//
	// NEVER CONSULTED WHEN THE PAYLOADS DIFFER. A position whose part is being
	// changed has to give its bin up whatever this says — the disposition is
	// about a bin the cell keeps, and there is no such bin in that case.
	// Blank reads as CarryoverReplace, so a row that predates the field
	// behaves exactly as it did.
	ChangeoverCarryoverDisposition CarryoverDisposition `json:"changeover_carryover_disposition,omitempty"`
	// RefillBy is which robot of a press-index pair fetches the back position's
	// replacement carrier (style_node_claims.refill_by).
	//
	// Robot 1 (clearing_robot, the default): R1 evacuates the full tote AND
	// fetches the replacement from InboundSource, dropping it on the back
	// position; R2 just indexes the on-deck carrier forward onto the press.
	//
	// Robot 2 (index_robot): R1 does the evacuation and stops. R2 indexes
	// forward and then goes for the replacement itself. One robot leaves the
	// cell as soon as the press is clear; the other owns the whole refill.
	//
	// IT IS THE STYLE'S. Two styles on one press may bring the back position
	// its next carrier with different robots, because the part decides it; a
	// recipe carries one value, applied to every part built from it. Nothing
	// warns when two styles differ. Read it through IndexRobotFetches.
	RefillBy protocol.RefillBy `json:"refill_by"`
	// KeyRoute names map points a leg from this claim should be routed
	// through, in order. It is SEER's keyRoute: per the vendor manual
	// (RDSCore HTTP API 2026-04-30, setOrder field table) a robot-SELECTION
	// assist, not a route constraint — the fleet still plans its own path, it
	// just prefers a robot for which these points are convenient.
	//
	// Empty is today's behaviour on every order in the plant and stays the
	// default: an unset keyRoute means SEER auto-picks. That matters more than
	// usual here, because a point that does not exist or is unreachable does
	// not degrade — it TERMINATES THE WAYBILL IMMEDIATELY ON ISSUE. Hence the
	// save-time resolution check in the handler: an unresolvable point stored
	// quietly is an order that dies at dispatch with no obvious cause.
	//
	// Per CLAIM rather than per order because the reason to want one is
	// geometry — a cell reached through a particular aisle — and geometry is
	// what a claim already describes.
	KeyRoute []string `json:"key_route,omitempty"`
	// KeyTask is SEER's sibling selection hint: "load" or "unload" (the
	// manual's literal values), preferring a robot already carrying out that
	// kind of task. Empty = auto-pick, which is every order in the plant
	// today.
	KeyTask     string `json:"key_task,omitempty"`
	AutoConfirm bool   `json:"auto_confirm"`
	Sequence    int    `json:"sequence"`
	// LinesideSoftThreshold is the per-claim soft cap for the release
	// qty-override prompt. Zero means "off" (default). When >0, the HMI
	// warns — but doesn't block — if the operator enters a qty greater
	// than 2× this value, catching typos before they become stranded
	// inventory.
	LinesideSoftThreshold int `json:"lineside_soft_threshold"`
	// ReuseCompatibleBins opts a press-index node into the no-swap shortcut:
	// when the next style produces the same payload AND the physical bin
	// at the node is empty, the planner skips the swap entirely. Saves a
	// robot trip when the press-index hardware can keep the same bin.
	// Default false preserves always-swap.
	ReuseCompatibleBins bool `json:"reuse_compatible_bins"`
	// AutoPush opts a consume manual_swap (unloader) claim into push-driven
	// dispatch: when the unloader window frees and a full bin of an allowed
	// payload exists in InboundSource, Edge asks Core for a U1 full-in on its own.
	// The gates that read it are the window's own taps and moves (CLEAR, PUSH
	// EMPTY, the U2's pickup, the U2's landing), through rePushOwnUnloader and
	// rePushOwnUnloaderIfUncovered (engine/wiring_completion.go). Useful for
	// finished-goods unloaders that should drain the FG supermarket
	// continuously.
	//
	// Every one of those gates follows a cycle the window already ran, so
	// AutoPush keeps a running unloader running; it does not start an idle one.
	// The other full-ins are the startup sweep (SweepPushUnloaders, once per
	// registration, AutoPush or not) and the U1 a produce release fires
	// (Engine.MaybeCreateUnloaderFullIn) on a capture_lineside disposition,
	// which a station's HMI never posts on a produce node: it comes from a
	// changeover evac at count 0, the sim's auto-operator, or an API client.
	// With AutoPush off, the unloader pulls only on those and on an operator's
	// full request. A fork-truck-fed unloader names no inbound source, and
	// offerUnloaderFulls asks nothing for it whatever this says. The threshold demand
	// signal was deleted 2026-08.
	//
	// For a Core-owned loader window it comes from the loader
	// (bin_loaders.auto_push) via Loader.SynthClaim.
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
	// Who wrote this row and from where. The flow composer makes the claim
	// table fully open — the floor writes the same rows the desktop does —
	// so every row says. All SERVER-STAMPED: a client never sends these.
	//
	// Source is one of ClaimSourceAdmin / HMI / Generated / Cloned; rows that
	// predate attribution read admin, because the desktop editor was the only
	// writer there was.
	Source string `json:"source"`
	// CalledBy is the session user (admin) or the station (hmi).
	CalledBy string `json:"called_by"`
	// UpdatedAt is set on every upsert. Nil on rows never touched since
	// attribution landed.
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
// press-index parent — one physical position of the press (front, paired, or
// second-paired) treated as an independent slot. The parent's SwapMode
// (two_robot_press_index) is replaced with this value so the planner routes
// it to the simple per-position builder rather than back into the press-index
// branch, and so protocol.SwapMode.IsTwoRobot reports false for it.
//
// NEVER PERSISTED. store/processes.UpsertClaim rejects it (it is absent from
// protocol.ConfigurableSwapModes), so style_node_claims never holds this
// value. A position carrying it exists only for the life of one changeover.
//
// DEFINED IN flowspec, aliased here. The changeover table has an arm for it
// and flowspec cannot import this package back (this package consults it), so
// the constant lives where the table is. One definition, two names.
const SwapModePressPosition = flowspec.SwapModePressPosition

// SynthesizePositionClaim builds a per-position claim from a parent
// press-index claim. CoreNodeName becomes the position's own name; SwapMode
// becomes the press_position marker; the press-index-only geometry field
// (PairedCoreNode) and the staging fields are zeroed
// (a single position uses direct trips, no staging hop, no A/B partner).
// Everything else — PayloadCode, InboundSource, OutboundDestination, Role,
// UOPCapacity, the tool-change marks — is copied from the parent.
//
// The synthesized claim keeps the PARENT's ID: per-position node tasks
// reference that ID so wiring lookups resolve back to the real persisted
// parent row. That is LOAD-BEARING and it is the OPPOSITE of the other
// synthesized claim in this package — Loader.SynthClaim leaves ID at 0 because
// a Core-owned loader window has no persisted row at all, and its callers must
// guard on that zero. A press position does have a row: its parent's. Zeroing this
// ID would strand every position task, because the task's FromClaimID/ToClaimID is
// how the position is resolved back. See the note at Loader.SynthClaim.
//
// Lives in domain, not engine, because BOTH the planner and the station view
// must derive this claim the same way. The planner synthesizes it to build
// the per-position orders; the view re-synthesizes it so a fanned-out position
// renders as a claimed node. Hopkinsville 2026-08-05 (P400, changeover 51,
// tote → bin): the planner had it, the view did not, and every claim-keyed UI
// gate failed closed on PLN_02/PLN_05 — the tile lit up release-ready while
// its modal rendered no buttons at all. Two robots sat at a staged wait for
// 19 minutes and the operator cancelled both orders to free them. One
// definition, two callers, so the two can never drift again.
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
	// ReuseCompatibleBins is press-index-only; clear it so the
	// reuse-compatible-bins shortcut doesn't try to apply per-position.
	c.ReuseCompatibleBins = false
	// One position of a press keeps no spare of its own: the spot is the
	// press claim's, and the press's changeover decides it from that claim.
	c.KeepStagedNode = ""
	return &c
}

// PositionClaimFromParent resolves the claim for a press position that owns changeover
// work but has no style_node_claims row of its own, given the PARENT claim the
// position's node task was planned against.
//
// This is the ONE derivation. Three consumers need it and they must agree:
//
//   - the planner, which synthesizes the position claims to build the per-position
//     orders (engine.PlanPressPositions),
//   - the station view, which re-derives them so a fanned-out position renders as
//     claimed rather than as an unclaimed node with no buttons,
//   - the per-node changeover actions and the cutover gate, which have to be
//     able to ADVANCE that position's task — the front position resolves by node name
//     and the back positions cannot, so before this they refused "target style
//     claim not found for node" and the task never left its live state. The
//     cutover gate blocks on any live task, so the whole changeover deadlocked
//     with cancel as the only exit.
//
// Returns nil for anything that is not a position of a press-index parent. A wrong
// claim is worse than none: the caller then reports its own honest refusal
// rather than acting on an invented configuration.
//
// The parent is found through the node task's FromClaimID / ToClaimID, which
// point at the real persisted parent row precisely because
// SynthesizePositionClaim keeps the parent's ID. See the contract note
// there.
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
// its own node, then the index position behind it. Blank names are dropped, so
// a press yields two and an ordinary single-node cell one.
//
// THE ONE PLACE THE GEOMETRY QUESTION IS DERIVED. "Which core nodes does this
// claim occupy" was answered by hand-writing the position fields into a literal at
// a dozen sites, which meant the question had no name and no reader could tell
// two spellings of it apart from two different questions. The duplication is
// not hypothetical: pressIndexExtensionPositions was extracted after the
// fan-out and the participant builder disagreed about a press's geometry, and
// that extraction reached two of the sites.
//
// UNGATED BY SWAP MODE, deliberately. A claim occupies the nodes it names,
// whatever mode it runs. A two_robot_press_index claim names its index
// positions behind the front; a sequential claim names its partner in
// PairedCoreNode too when it has one (a one-node line leaves it blank, final
// brief 2b), so this is not "the front node" for every other mode. (No other mode's row is stored with a
// paired name: the save drops it, NodeClaimInput.SavedPair; a claim built in
// memory can still carry one.) A caller that needs only the positions a swap
// works from asks DependentPositions, which carries the mode gate; folding a
// gate in here would make one function answer two questions.
//
// Nil-safe: a claim that does not exist occupies nothing, which removes a nil
// check from every call site rather than moving it. Returns nil rather than an
// empty slice when there is nothing to return, matching the free functions it
// replaces.
func (c *NodeClaim) Positions() []string {
	if c == nil {
		return nil
	}
	return nonBlank(c.CoreNodeName, c.PairedCoreNode)
}

// ExtensionPositions returns the index position BEHIND this claim's own node:
// the paired position, dropped when blank.
//
// IT IS NOT Positions()[1:]. The front node can itself be blank on a partly
// built claim, and a tail-slice would then silently return the paired position
// as though it were the front. Both derive from the same walk instead.
//
// THE SCOPE IS THE POINT, and it is why this is a second method rather than a
// parameter. A split cell's positions (Positions) want the front first; the
// planner's walk of the positions no diff stands on (DependentPositions, behind
// the mode gate) must NOT include it, because the front is already the diff's
// own node. A
// single function with an includeFront flag would put that difference at the
// call sites as a boolean, which is where it was before it had a name.
func (c *NodeClaim) ExtensionPositions() []string {
	if c == nil {
		return nil
	}
	return nonBlank(c.PairedCoreNode)
}

// IsPressIndex reports whether the claim runs two_robot_press_index: the one
// spelling of the mode gate, for a reader that means the Index type itself
// (rule 9's "an Index press on the same positions", the press pass's policy).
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
// of "is this an A/B pair" (brief M, M5): it was two, "Sequential and paired"
// and "paired and not Index", which agree on every claim the save stores (the
// save keeps a paired name only where flowspec allows one,
// NodeClaimInput.SavedPair) and differed on a row written around it. Nil-safe.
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
// (store.TestFedShapeIsTheDependentPositions_ThroughTheSave).
//
// It is ExtensionPositions behind the mode gate, the pair nine sites wrote by
// hand. The definition is pinned to the step builders, not called into them:
// TestDependentPositions_AreTheBuildersNonLinePositions builds every mode's
// swap and finds exactly these positions among the claim's non-line nodes its
// steps lift from or set down on.
func (c *NodeClaim) DependentPositions() []string {
	if !c.WorksSecondPosition() {
		return nil
	}
	return c.ExtensionPositions()
}

// Positions is the input-shape twin of NodeClaim.Positions — the same question
// asked of a claim that is not stored yet, which is what validation sees.
//
// A second call of the same helper rather than a conversion, for the reason
// NodeClaimInput.IsLoaderNode gives: building a NodeClaim from an input just to
// ask this would invent values the submitter did not send.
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
// accepts. For source nodes with an allowed list, returns that list.
// Otherwise returns a single-element list with the primary payload code.
//
// Method lives on domain.NodeClaim because it reads only the claim's
// own fields and uses no external state — pure data access, not
// persistence.
func (c *NodeClaim) AllowedPayloads() []string {
	if len(c.AllowedPayloadCodes) > 0 {
		return c.AllowedPayloadCodes
	}
	if c.PayloadCode != "" {
		return []string{c.PayloadCode}
	}
	return nil
}

// IsLoaderNode reports whether this claim describes a forklift-managed
// loader/unloader window rather than a robot-served line cell.
//
// THE ONE PLACE THE LOADER QUESTION IS DERIVED. Everything that needs to know
// whether it is looking at a loader asks here; nothing else compares SwapMode
// to manual_swap. Before this existed the question was asked by pattern-matching
// the mode field at forty-odd sites, which meant the concept had no name and a
// reader who wanted to know what a loader is had to find the sites and infer it.
// See the swap-mode law on protocol.SwapMode for why a gate may not read a mode
// name, and protocol_test.TestLoaderQuestionHasOneDerivationPoint for the guard
// that keeps the derivations countable.
//
// WHY THE MODE FIELD IS STILL WHAT IT READS. manual_swap is still the value a
// loader claim carries: the claim a Core-owned loader window is synthesized into
// (synthLoaderClaim) has it, and the operator board's JavaScript reads it off the
// wire. It is no longer AUTHORED here. protocol.ConfigurableSwapModes excludes it,
// so UpsertClaim and ValidateNodeClaim refuse it; the editor's dropdown does not
// offer it (processes_enum_drift_test.go pins that); and a stored row is moved to
// style_node_claims_quarantine by the loader sync. So the value is the STORAGE
// for a node-kind fact, and this method is the boundary: one derivation, and
// callers that name the concept instead of matching a string.
//
// Nil-safe because most callers reach a claim through a lookup that can miss,
// and "there is no claim" is not a loader — folding that in here removes a
// nil check from every call site rather than moving it.
func (c *NodeClaim) IsLoaderNode() bool {
	return c != nil && c.SwapMode == protocol.SwapModeManualSwap
}

// InboundWaitsAt is where a steady swap's new cart waits for the line: the
// inbound staging when one is set; else, with no keep-staged spot, the source,
// for "No staging" is stored blank and means the supply waits under the new
// cart where it stands (brief J J1); else "". The steady builder that holds a
// supply at its staging (BuildTwoRobotSwapSteps) and REQUEST's check ask this,
// never the field, so a blank staging and a staging equal to the source build
// the same steps (TestBuildSwapDispatch_TwoRobot_NoStagingWaitsAtTheSource). A
// changeover asks rule 6 instead (engine changeoverPlaces.newBinWaitsAt),
// which looks at the leaving style's staging before the source. A reader that
// asks which node the engineer named as staging still reads the field.
// Nil-safe.
func (c *NodeClaim) InboundWaitsAt() string {
	switch {
	case c == nil:
		return ""
	case c.InboundStaging != "":
		return c.InboundStaging
	case c.KeepStagedNode == "":
		return c.InboundSource
	}
	return ""
}

// ActsAsUnloader is Loader.ActsAsUnloader read off a loader window's claim:
// role consume, or a stage-2 window (TakesBare) whatever its role. Nil-safe:
// no claim is no unloader.
func (c *NodeClaim) ActsAsUnloader() bool {
	return c != nil && ActsAsUnloader(LoaderRole(c.Role), c.TakesBare)
}

// DemandLevel is the UOP count this claim is judged against — the ONE
// derivation of the number, for the decision and for the record it writes.
//
// ── WHY IT IS ONE FUNCTION AND NOT TWO NUMBERS READ IN PLACE ────────────────
//
// A claim carries two candidates, reorder_point and the payload's capacity, and
// every site that needed the level picked one by hand. evaluateCellLevel read
// reorder_point, evaluateProduceLevel read UOPCapacity and never looked at
// reorder_point at all, and openCellEpisode stamped reorder_point onto the
// episode for BOTH roles. So a produce cell's episode reported a level that
// nothing had compared anything to, and on a produce claim with no reorder
// point — which is every produce claim deployed at either plant — that
// level was recorded as zero. With one derivation the record cannot name a
// number the decision did not use.
//
// ── CONSUME: THE REORDER POINT, INCLUDING ITS ZERO ──────────────────────────
//
// reorder_point = 0 is the documented opt-out and the legacy default on every
// claim nobody has edited. It means "this cell does not auto-order", not "this
// cell is out of parts at zero", and returning the zero here is what lets the
// callers' level <= 0 guards keep saying so.
//
// ── PRODUCE: THE REORDER POINT ONLY WHEN IT IS EARLIER THAN FULL ────────────
//
// A produce cell fills toward capacity, so its level is the count at which it
// should ask for its empty. Capacity is the LATEST such count — ask then and
// the press waits out the whole delivery leg holding a bin it can no longer add
// to, which for Hopkinsville totes to a press is a p50 of 1135 s. A reorder
// point strictly between zero and capacity is an engineer saying "ask this
// early", and it is honoured.
//
// Outside that interval the reorder point is not a level and capacity is what
// the claim decides at:
//
//   - 0 is the opt-out spelling, and a produce cell cannot opt out of noticing
//     that its bin is full — the bin stops accepting parts whether or not
//     anybody set a reorder point. So it falls back to capacity, which is what
//     the produce evaluator has always done, and no deployed claim moves.
//   - at or above capacity is unreachable: a bin cannot hold more than it
//     holds, so honouring it literally would mean a cell that never asks at
//     all. Falling back to capacity is strictly better than never asking, and
//     store/processes logs the combination once per claim load so the
//     configuration is visible rather than silently overridden.
//   - a capacity of 0 means the payload catalog has no row for this payload
//     yet (see store/internal/capacity), and the answer is 0 — no level. A
//     reorder point cannot stand in for it: the callers would then order
//     against a denominator nobody knows, which is a decision moving on a
//     claim nobody configured.
//
// Nil-safe for the same reason IsLoaderNode is: the callers reach a claim
// through lookups that can miss, and "there is no claim" is no level.
func (c *NodeClaim) DemandLevel() int {
	if c == nil {
		return 0
	}
	return protocol.ClaimDemandLevel(c.Role, c.ReorderPoint, c.UOPCapacity)
}

// ── STRICT PACK: THE CAP, THE TOLERANCE, THE RELEASE ────────────────────────
//
// One decider for a strict claim's numbers. The PLC tick's cap
// (engine strictPackFor), the RELEASE's declaration
// (engine declaredFull) and the tile's label (StationNodeView.ReleaseShort)
// all read these, so the tile cannot say RELEASE where the release ships
// short, nor RELEASE SHORT where it declares full.

// MaxPackTolerancePct is the largest miscount tolerance a claim may carry, a
// percent of the pack. The plant asked for 5 to 10; the cap stops a typo from
// booking half-empty bins full (SYNTH-round1 D3).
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
	return fmt.Sprintf("Most held off the cart is a number of parts, 0 or more; %d is out of range", n)
}

// NegativeCountRefusal is the sentence for a count setting typed below zero:
// the reorder point and the lineside soft threshold, each compared with a
// seat's or a pile's count (owner, 2026-11-19: a person can never type a
// negative). "" when n is 0 or more. Pinned by TestValidateNodeClaim_NegativeCountSettings.
func NegativeCountRefusal(label string, n int) string {
	if n >= 0 {
		return ""
	}
	return fmt.Sprintf("%s is a count, 0 or more; %d is out of range", label, n)
}

// StrictPackApplies is the gate for the strict arm: the claim carries
// strict_pack, is a produce claim, and has a pack (UOPCapacity, resolved from
// the catalog on every read; the claim holds no copy, since Edge v60, and a
// produce bin's resident payload is "" for the whole fill, so neither is
// read). The seat's active_claim_id is not read: it is NULL on a seat never
// through a changeover, a Clear or a Record Count, which would leave the arm
// off at exactly the seats it is for. A bin still bound under an outgoing claim
// after a cutover is the case the pointer could tell apart; the tick matches
// the active style's claim and the cutover clears the departing part's hold,
// so that bin is capped at the incoming pack only for the ticks that land on
// it before it leaves. The mode is not read: the cap is per seat. A strict
// claim with no pack is logged where the claim is read
// (store/processes logStrictPackWithoutPack), so the arm is never off in
// silence. Nil-safe: no claim, no cap.
func (c *NodeClaim) StrictPackApplies() bool {
	return c != nil && c.StrictPack && c.Role == protocol.ClaimRoleProduce && c.UOPCapacity > 0
}

// ConsumeDraw is the pieces a consume stroke of step counted cycles takes:
// step × PiecesPerCycle, a claim built without a catalog read (0) counting 1.
// The owner's example: 8 per cycle draws an 800-piece bin to 0 in 100 cycles.
// A draw bigger than what is left takes the count below 0, as any stroke does.
// Pinned by TestConsume_DrawsPiecesPerCycleAtEveryConsumePath.
func (c *NodeClaim) ConsumeDraw(step int) int {
	return c.ConsumeDrawAt(step, c.PiecesPerCycle)
}

// ConsumeDrawAt is ConsumeDraw at the ratio of the bin bound at the seat
// (Engine.seatRatio), which is the claim's own unless the bin is another part:
// step × ratio, a ratio below 1 counting 1.
func (c *NodeClaim) ConsumeDrawAt(step, ratio int) int {
	return step * max(ratio, 1)
}

// CappedPack is the pack the strict arm caps the seat's bound bin at, or 0
// when StrictPackApplies says it does not apply.
func (c *NodeClaim) CappedPack() int {
	if !c.StrictPackApplies() {
		return 0
	}
	return c.UOPCapacity
}

// HoldCap is the most the claim's seat may set aside: one pack (UOPCapacity,
// 0 with no pack), or less where the claim is strict and names a HoldLimit
// below the pack. Nil-safe: no claim, 0. The engine's holdCap reads it, so the
// strict split, the hold between bins and the flip carry stop at one number.
func (c *NodeClaim) HoldCap() int {
	if c == nil {
		return 0
	}
	if c.StrictPackApplies() && c.HoldLimit > 0 && c.HoldLimit < c.UOPCapacity {
		return c.HoldLimit
	}
	return c.UOPCapacity
}

// PackTolerance is the claim's miscount tolerance in parts:
// max(1, floor(pack × pct / 100)), or 0 with no percentage or no strict pack.
// Floor, so it never forgives more than the percent typed; at least one, so a
// percentage on a small pack never silently means none (5% of 10 is 1). 132 at
// 5% is 6, at 10% is 13. The save refuses a percent past MaxPackTolerancePct
// (ValidateNodeClaim).
func (c *NodeClaim) PackTolerance() int {
	pack := c.CappedPack()
	if pack == 0 || c.PackTolerancePct <= 0 {
		return 0
	}
	return max(1, pack*c.PackTolerancePct/100)
}

// DeclaresFullAt is the pack a station's RELEASE of a bin counted at n
// declares the bin full at, or 0 for none (the counted number ships alone): a
// strict claim, a bin short of its pack (0 < n < pack), a tolerance, and the
// shortfall within it (pack − n ≤ PackTolerance). A count at or above the pack
// is never declared; it ships as counted. Which doors may declare (a station's
// RELEASE, never a changeover's evac) is the engine's (declaredFull).
func (c *NodeClaim) DeclaresFullAt(n int) int {
	pack, tol := c.CappedPack(), c.PackTolerance()
	if pack == 0 || tol == 0 || n <= 0 || n >= pack || pack-n > tol {
		return 0
	}
	return pack
}

// ReleaseShort says a station's RELEASE of a bin counted at n ships short: a
// strict claim, a bin short of its pack (0 < n < pack), and no declaration
// (DeclaresFullAt is 0) — the bin leaves at its real count and Core judges it
// unfinished. The tile's button reads RELEASE SHORT then, so the operator can
// wait for the pack.
func (c *NodeClaim) ReleaseShort(n int) bool {
	pack := c.CappedPack()
	return pack > 0 && n > 0 && n < pack && c.DeclaresFullAt(n) == 0
}

// ReleaseFullAt is the pack a person's RELEASE FULL declares a bin counted at
// n full at, or 0 for none: a strict claim and a bin short of its pack
// (0 < n < pack), however far short. It is the other answer to RELEASE SHORT:
// the person at the line says the cart is full when the count says it is not
// (the count is the PLC's, and a stroke it never counted is not on it). Core
// stamps the pack and keeps the counted number on the stamp's row, so the gap
// is on record. A count at or above the pack is never declared.
func (c *NodeClaim) ReleaseFullAt(n int) int {
	pack := c.CappedPack()
	if pack == 0 || n <= 0 || n >= pack {
		return 0
	}
	return pack
}

// Ptr returns a pointer to v. It exists for the absent-means-untouched fields
// on NodeClaimInput below, which cannot be written as &true / &1 inline.
func Ptr[T any](v T) *T { return &v }

// ── CARRY-OVER PARTS ────────────────────────────────────────────────────────
//
// A changeover where a marked position's part is COMMON to both styles: style A
// runs part 123 on that position and so does style B. The position is still marked,
// because the tool change still needs the floor space — but the bin it holds is
// one the cell will want back, and the default treatment sends it away and
// fetches an identical empty to replace it.
//
// Three answers, and which one is right is a property of the part and the cell,
// not something the planner can derive:
//
//	replace          — today's behaviour. The bin goes wherever this cell's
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

// CarryoverFor is the claim's disposition, normalised: blank reads as replace,
// so a row written before the column existed behaves as it always did.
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
		// Falls back to clearing when the cell has nowhere to park it. The
		// SAVE refuses this combination by name (see claim validation), so
		// reaching here means a row written before that gate existed — and
		// clearing is the safe direction: the floor space is freed either way,
		// and the bin comes back through the supermarket instead of from a
		// staging spot that does not exist.
		if from == nil || from.OutboundStaging == "" {
			return ClearanceClear
		}
		return ClearanceRoundTrip
	default:
		return ClearanceClear
	}
}

// ToolingClearanceApplies reports whether a marked press actually clears
// anything in this changeover.
//
// A press every one of whose marked positions is keeping its part lineside is not
// doing a clearance at all — the tool change still happens, but no bin moves
// and no material arrives, which is exactly what the diff engine already
// answers for an unmarked position with a common part. So the marked-position arm
// stands down and lets it, rather than inventing an evacuation that this
// pass would then have to un-plan.
//
// ONE position that must be cleared is enough to keep the press in scope.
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
// node — its own, or either index position behind it.
//
// Kept as a free function rather than promoted to a method: both callers are in
// this package, and the geometry it asks about is already exported as Positions.
func claimOccupies(c *NodeClaim, coreNode string) bool {
	return coreNode != "" && slices.Contains(c.Positions(), coreNode)
}

// MarkedEvacNodes is every node this claim marks for changeover clearance, in
// the order the operator selected them.
//
// ── THE MARKS NAME NODES, AND THAT IS THE WHOLE MODEL ──────────────────────
//
// They used to name POSITIONS — "front"/"paired"/"second" — resolved against
// the claim's position fields. That was never a domain
// concept; it was an accommodation for a schema fact, that an index-paired node
// has no style_node_claims row of its own and so nowhere to carry a flag. The
// accommodation leaked into the plant file, the API and the UI, and it carried
// a press-shaped enumeration with it: exactly three slots, named for a press,
// on a feature that applies to any cell a human has to set up.
//
// Clearing a node is a NODE operation. Everything downstream already worked
// that way — the plan, the tasks, the orders and every map in the tooling pass
// are keyed by core node — so the position vocabulary survived exactly one hop,
// at config-read, and buying nothing.
//
// The one thing the indirection did buy was that marks followed a re-pairing.
// That is a liability, not a feature: it silently re-targets a physical
// clearance onto a different node. Validation refuses a marked node this claim
// does not occupy, so the same edit is now a save-time refusal instead.
//
// A mark the layout no longer holds is dropped here rather than returned as a
// phantom, which keeps a stale row planning the evacuations it can actually do.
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
// refuses marks on a loader card.
//
// ── THE OUTGOING CLAIM OWNS THE ANSWER ────────────────────────────────────
//
// The question is "which bins are physically in the way of the tool change".
// The bins on the cell at that moment were put there by the OUTGOING setup
// and belong to the outgoing style; the incoming style has not placed
// anything yet. So the claim that knows is the one being replaced.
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
	// UOPCapacity IS NOT A WRITE. The store never writes the column: the
	// value is resolved from the payload catalog on every read, keyed on the
	// payload code above, and Expand and InputFromClaim do not echo it. What
	// still sets it is the engine tests' seed seam, which writes it into the
	// catalog (engine/legacy_claim_seed_test.go seedClaimCapacity). No API
	// decodes this shape any more (the claim editor routes went, pick-a-part U6).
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
	// ALL SIX ARE POINTER-TYPED — absent means leave the stored value alone.
	// See the contract block below, and the same-named fields on NodeClaim for
	// what each one means.
	//
	// The first version of this shipped only the index-robot flag as a pointer,
	// on the argument that the claim editor owns controls for the other five
	// and therefore always has an opinion. The editor does. It is not the only
	// writer: the replenishment admin page reads a claim, re-sends a subset,
	// and changing a reorder point wiped the press's evacuation positions, its
	// evacuation destination, the loader card and the key route. "The one UI I
	// am thinking of always fills this in" is not a property of a struct, and
	// the pointer is what makes the class unrepresentable rather than fixing
	// each caller as it is discovered.
	ChangeoverEvacNodes *[]string `json:"changeover_evac_nodes,omitempty"`
	// ChangeoverCarryoverDisposition follows the same absent-means-untouched
	// contract as every field here: nil leaves the stored value alone, which is
	// what stops a partial update from silently resetting a cell's answer to
	// the default.
	ChangeoverCarryoverDisposition *CarryoverDisposition `json:"changeover_carryover_disposition,omitempty"`
	RefillBy                       *protocol.RefillBy    `json:"refill_by,omitempty"`
	KeyRoute                       *[]string             `json:"key_route,omitempty"`
	KeyTask                        *string               `json:"key_task,omitempty"`
	AutoConfirm                    bool                  `json:"auto_confirm"`
	LinesideSoftThreshold          int                   `json:"lineside_soft_threshold"`
	ReuseCompatibleBins            bool                  `json:"reuse_compatible_bins"`
	AutoPush                       bool                  `json:"auto_push"`
	// ── ABSENT MEANS LEAVE UNTOUCHED ────────────────────────────────────
	//
	// These are columns no single writer owns. updateClaim writes every
	// column it is given, and a value type cannot say "I have no opinion" —
	// it says 0, "" or false. So the claims editor, which has controls for
	// none of these, reset board order to 0 and both flags to false on
	// EVERY save of an unrelated field. The auto_reorder case had already been patched by
	// hand in the UI (read the claim back, echo the value); that is the same
	// disease treated one field at a time, and it is deleted with this.
	//
	// A pointer is the fix at the contract rather than at each caller: nil
	// means the writer is not speaking about this column. On INSERT they
	// take their documented defaults (sequence = next free, flags off).
	AutoReorder    *bool   `json:"auto_reorder,omitempty"`
	KeepStagedNode *string `json:"keep_staged_node,omitempty"`
	Sequence       *int    `json:"sequence,omitempty"`

	// ── ATTRIBUTION: SERVER-STAMPED, NEVER DECODED FROM A BODY ─────────
	// json:"-" on all four: a client cannot set them, whatever it sends. The
	// handler that owns the write stamps Source and CalledBy after decoding
	// (the admin editor: 'admin' + session user; the station: 'hmi' + station).
	// An empty Source reads as admin at the store, so internal callers that
	// say nothing get the same answer a legacy row does.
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
//
// Deliberately TWO values. A richer evac/supply/both vocabulary was rejected in
// review because it duplicates data the task row already owns; participants
// answer "is this node part of the changeover", not "what work happens there".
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
