package domain

import (
	"shingo/protocol"
)

// ── THE FLOW ─────────────────────────────────────────────────────────────────
//
// A flow is what the composer authors: one cell per position, the
// style_node_claims row seen from the floor (the columns a person can reason
// about on a picture of the press). A FlowCell's JSON keys are the ones
// ValidateFlowPreset reads, so a preset is a flow with the parts blank
// (PIN: TestFlowCollapse_CellKeysAreThePresetKeys). Collapse and Expand lose
// nothing between a cell and a claim: Expand(Collapse(c), &c) writes c back
// and Collapse reads the same cell out of what Expand wrote.
// PIN: TestFlowRoundTrip_ExpandCollapseWritesTheClaimBack,
// TestFlowRoundTrip_CollapseReadsTheCellOutOfAnInsert.

// FlowCell is one position of a flow.
type FlowCell struct {
	CoreNodeName string             `json:"core_node_name"`
	Role         protocol.ClaimRole `json:"role"`
	SwapMode     protocol.SwapMode  `json:"swap_mode"`
	// PayloadCode is the part. Blank in a preset; a saved flow should carry one.
	PayloadCode string `json:"payload_code"`
	// The partner and routing fields are omitted when blank, and the four
	// above are not: a cell always has its identity (position, role,
	// choreography, part), and these are optional furniture, blank on most
	// positions, so spelling them out cost about a third of every cell's
	// bytes. Safe because both sides normalise: composer-model.js reads each as
	// `c.field || ''` and builds the save body from its own state, and Expand
	// maps a blank cell field to a blank column.
	PairedCoreNode      string `json:"paired_core_node,omitempty"`
	InboundSource       string `json:"inbound_source,omitempty"`
	InboundStaging      string `json:"inbound_staging,omitempty"`
	OutboundStaging     string `json:"outbound_staging,omitempty"`
	OutboundDestination string `json:"outbound_destination,omitempty"`
	// PartialDestination is where this cell's carrier goes when it leaves the
	// line unfinished, to wait and be called back; blank = where a full goes.
	PartialDestination string `json:"partial_destination,omitempty"`
	// ChangeoverEvacNodes marks which of this cell's positions hold bins that
	// are in the way of a setup.
	ChangeoverEvacNodes []string `json:"changeover_evac_nodes,omitempty"`
	// ChangeoverPairedStaging is where the paired position's new bin waits
	// during a tool change (NodeClaim.ChangeoverPairedStaging): a place on the
	// picture, as the stagings are, so the cell carries it and a preset or a
	// recipe carries it with the cell.
	ChangeoverPairedStaging string `json:"changeover_paired_staging,omitempty"`
	// KeyRoute is "robot drives via": ordered waypoints, validated against the
	// vendor map, never against the node list.
	KeyRoute []string `json:"key_route,omitempty"`
	// Advanced is the desktop's Advanced sheet: the columns the picture has no
	// line for, carried on the position they belong to. Nil is no opinion,
	// the standing case (every station save, and every desktop save nobody
	// opened the sheet on), and Expand's carry-through from the stored row
	// answers. Non-nil is an engineer's Apply, and the draft is authoritative.
	// Collapse does not fill it: a preset's cells carry a flow, not a policy
	// (a recipe's policy is its groups', RecipeAdvanced), and the desktop
	// reads the sheet's values from ComposerStyle.Advanced.
	Advanced *FlowAdvanced `json:"advanced,omitempty"`
}

// FlowAdvanced is a claim's columns the flow does not draw, and the one place
// a flow carries them: the desktop's Advanced sheet for a position. Every
// field is a plain value and all are written together, since Apply hands the
// whole set back; untouched is the pointer on FlowCell. A zero is the default
// and is not sent: the model's advancedFor merges over ADVANCED_DEFAULTS,
// absent or null reading as the default. Two fields are always sent:
// allowed_payload_codes, whose empty list must be sayable, and the carry-over
// disposition, where blank means replace. omitempty marshals only, so a save
// that sends every key still writes every column.
type FlowAdvanced struct {
	// AllowedPayloadCodes is the other parts this position counts as its own:
	// its readers take a carrier, pile or bin of a listed part as this
	// position's (the changeover gate, counting, the lineside piles, Core's
	// sourceability); none brings a second part to the line. Set explicitly
	// here, it beats Expand's degenerate-list guess.
	AllowedPayloadCodes []string `json:"allowed_payload_codes"`
	// ReorderPoint / AutoReorder are the replenishment policy: the point the
	// engineer set (0 is off) and whether reaching it asks for a bin.
	ReorderPoint          int  `json:"reorder_point,omitempty"`
	AutoReorder           bool `json:"auto_reorder,omitempty"`
	LinesideSoftThreshold int  `json:"lineside_soft_threshold,omitempty"`
	AutoPush              bool `json:"auto_push,omitempty"`
	// CarryoverDisposition is the changeover special that is not a position on
	// the picture.
	CarryoverDisposition CarryoverDisposition `json:"changeover_carryover_disposition"`
	// KeepStagedNode is the node this position's full or empty comes from
	// instead of the inbound source, with a spare kept standing on it. Blank is
	// off. The modal draws it where flowspec says the mode uses it: every swap
	// mode.
	KeepStagedNode string `json:"keep_staged_node,omitempty"`
	// RefillBy (which robot brings the next carrier) describes the cell's
	// hardware, so the modal's note says it is the same for every part here.
	RefillBy protocol.RefillBy `json:"refill_by,omitempty"`
	// AutoConfirm is station policy; the plant setting applies unless set.
	AutoConfirm bool `json:"auto_confirm,omitempty"`
	// Sequence is the order the loader board draws this position in: not
	// choreography, and the picture has no line for it. Expand speaks it only
	// when the cell carries an Advanced, so the store's next-free-slot
	// assignment survives every save nobody opened the sheet on.
	Sequence int `json:"sequence,omitempty"`
	// CurtainRequired is the light-curtain interlock's style tie: this part's
	// full-bin releases at this node wait for the node's curtain tag
	// (NodeClaim.CurtainRequired).
	CurtainRequired bool `json:"curtain_required,omitempty"`
	// StrictPack caps the position's bound bin at its pack (NodeClaim.StrictPack).
	// A produce setting; flowspec forbids it on consume claims and loader cards.
	StrictPack bool `json:"strict_pack,omitempty"`
	// PackTolerancePct is the strict claim's miscount tolerance, a percent of
	// the pack (NodeClaim.PackTolerancePct). Forbidden where StrictPack is; the
	// sheet draws it only while strict pack is on.
	PackTolerancePct int `json:"pack_tolerance_pct,omitempty"`
	// HoldLimit is the most a strict seat sets aside off the cart, 0 for one
	// pack (NodeClaim.HoldLimit). Forbidden where StrictPack is; the sheet
	// draws it only while strict pack is on.
	HoldLimit int `json:"hold_limit,omitempty"`
}

// AdvancedOf is the claim's advanced columns as the modal shows them. Nil in,
// nil out — "+ Add a position" has no prior and the modal opens on the INSERT
// defaults, which is the zero value with one exception the store shares: a
// blank carryover disposition reads as replace.
func AdvancedOf(c *NodeClaim) *FlowAdvanced {
	if c == nil {
		return nil
	}
	a := &FlowAdvanced{
		AllowedPayloadCodes:   cloneStrings(c.AllowedPayloadCodes),
		ReorderPoint:          c.ReorderPoint,
		AutoReorder:           c.AutoReorder,
		LinesideSoftThreshold: c.LinesideSoftThreshold,
		AutoPush:              c.AutoPush,
		CarryoverDisposition:  CarryoverFor(c),
		KeepStagedNode:        c.KeepStagedNode,
		RefillBy:              c.RefillBy.OrDefault(),
		AutoConfirm:           c.AutoConfirm,
		Sequence:              c.Sequence,
		CurtainRequired:       c.CurtainRequired,
		StrictPack:            c.StrictPack,
		PackTolerancePct:      c.PackTolerancePct,
		HoldLimit:             c.HoldLimit,
	}
	return a
}

// No cell is locked: a save cannot flatten a column the composer does not
// author, because Expand copies the unspoken columns from the prior claim and
// leaves the pointer-gated ones nil
// (PIN: TestFlowCarryThrough_SaveLeavesEveryUnspokenColumnAlone), and
// flow_composer_enabled says whether a process's operator may change the flow
// at all.

// Collapse is the cell a claim reads as. Pure.
func Collapse(c NodeClaim) FlowCell {
	return FlowCell{
		CoreNodeName:            c.CoreNodeName,
		Role:                    c.Role,
		SwapMode:                c.SwapMode,
		PayloadCode:             c.PayloadCode,
		PairedCoreNode:          c.PairedCoreNode,
		InboundSource:           c.InboundSource,
		InboundStaging:          c.InboundStaging,
		OutboundStaging:         c.OutboundStaging,
		OutboundDestination:     c.OutboundDestination,
		ChangeoverEvacNodes:     cloneStrings(c.ChangeoverEvacNodes),
		PartialDestination:      c.PartialDestination,
		KeyRoute:                cloneStrings(c.KeyRoute),
		ChangeoverPairedStaging: c.ChangeoverPairedStaging,
	}
}

// Expand is the write for a cell: the NodeClaimInput UpsertClaim takes. Of
// the columns the store writes on every update (updateClaim), the cell
// supplies its own (role, swap mode, part, paired position, the four routing
// fields, the partial destination); the rest are copied from the prior claim,
// or take the INSERT defaults with none, since a value type cannot say "no
// opinion". Of the pointer-gated columns it speaks the three the cell carries
// (evac nodes, paired staging, key route) and leaves the rest nil. StyleID
// comes from the prior. A prior's degenerate allowed list, exactly its one
// payload, follows the cell's payload. A cell's Advanced, applied last,
// overrides every column FlowAdvanced holds.
func Expand(cell FlowCell, prior *NodeClaim, source, calledBy string) NodeClaimInput {
	in := NodeClaimInput{
		CoreNodeName:        cell.CoreNodeName,
		Role:                cell.Role,
		SwapMode:            cell.SwapMode,
		PayloadCode:         cell.PayloadCode,
		PairedCoreNode:      cell.PairedCoreNode,
		InboundSource:       cell.InboundSource,
		InboundStaging:      cell.InboundStaging,
		OutboundStaging:     cell.OutboundStaging,
		OutboundDestination: cell.OutboundDestination,
		PartialDestination:  cell.PartialDestination,
		ChangeoverEvacNodes: Ptr(nonNilStrings(cell.ChangeoverEvacNodes)),
		// The cell carries the paired position's hold, so it speaks it.
		ChangeoverPairedStaging: Ptr(cell.ChangeoverPairedStaging),
		KeyRoute:                Ptr(nonNilStrings(cell.KeyRoute)),
		Source:                  source,
		CalledBy:                calledBy,
	}
	if prior != nil {
		in.StyleID = prior.StyleID
		in.ReorderPoint = prior.ReorderPoint
		in.AllowedPayloadCodes = cloneStrings(prior.AllowedPayloadCodes)
		if len(prior.AllowedPayloadCodes) == 1 && prior.AllowedPayloadCodes[0] == prior.PayloadCode {
			in.AllowedPayloadCodes = []string{cell.PayloadCode}
		}
		in.AutoConfirm = prior.AutoConfirm
		in.LinesideSoftThreshold = prior.LinesideSoftThreshold
		in.ReuseCompatibleBins = prior.ReuseCompatibleBins
		in.AutoPush = prior.AutoPush
		// No FlowCell field names the containment route or the curtain tie,
		// both unconditional columns, so they are carried from the prior.
		// PIN: TestExpand_CarriesContainmentAndCurtainFromThePrior.
		in.ContainmentDestination = prior.ContainmentDestination
		in.CurtainRequired = prior.CurtainRequired
		// The pack cap, its tolerance and its hold limit are the same kind of
		// column: no FlowCell field names them, so a save that never opened
		// the modal keeps them from the prior.
		in.StrictPack, in.PackTolerancePct, in.HoldLimit = prior.StrictPack, prior.PackTolerancePct, prior.HoldLimit
	}
	// The Advanced sheet last, so an engineer's opinion beats the carry-through
	// and the degenerate-list guess; nil leaves everything above as it is. Five
	// of its fields are pointer-gated columns, spoken only here; nine are
	// unconditional ones that replace the prior's copy.
	if a := cell.Advanced; a != nil {
		in.AllowedPayloadCodes = cloneStrings(a.AllowedPayloadCodes)
		in.ReorderPoint = a.ReorderPoint
		in.LinesideSoftThreshold = a.LinesideSoftThreshold
		in.AutoPush = a.AutoPush
		in.AutoConfirm = a.AutoConfirm
		in.AutoReorder = Ptr(a.AutoReorder)
		in.KeepStagedNode = Ptr(a.KeepStagedNode)
		in.RefillBy = Ptr(a.RefillBy.OrDefault())
		in.ChangeoverCarryoverDisposition = Ptr(a.CarryoverDisposition)
		in.Sequence = Ptr(a.Sequence)
		in.CurtainRequired = a.CurtainRequired
		in.StrictPack, in.PackTolerancePct, in.HoldLimit = a.StrictPack, a.PackTolerancePct, a.HoldLimit
	}
	return in
}

// InputFromClaim is the write that rewrites a stored claim as it is: every
// column spoken, the pointer-gated ones included. The process settings'
// containment stamp rewrites claims through it (ProcessService), and the
// saved-setups report puts a stored claim in front of the leg rule with it.
func InputFromClaim(c NodeClaim) NodeClaimInput {
	return NodeClaimInput{
		StyleID:             c.StyleID,
		CoreNodeName:        c.CoreNodeName,
		Role:                c.Role,
		SwapMode:            c.SwapMode,
		PayloadCode:         c.PayloadCode,
		ReorderPoint:        c.ReorderPoint,
		InboundStaging:      c.InboundStaging,
		OutboundStaging:     c.OutboundStaging,
		InboundSource:       c.InboundSource,
		OutboundDestination: c.OutboundDestination,
		// Echoed like every column, so a rewrite through here wipes none; the
		// containment stamp sets its route on top.
		ContainmentDestination:         c.ContainmentDestination,
		PartialDestination:             c.PartialDestination,
		CurtainRequired:                c.CurtainRequired,
		StrictPack:                     c.StrictPack,
		PackTolerancePct:               c.PackTolerancePct,
		HoldLimit:                      c.HoldLimit,
		AllowedPayloadCodes:            cloneStrings(c.AllowedPayloadCodes),
		PairedCoreNode:                 c.PairedCoreNode,
		ChangeoverEvacNodes:            Ptr(nonNilStrings(c.ChangeoverEvacNodes)),
		ChangeoverCarryoverDisposition: Ptr(c.ChangeoverCarryoverDisposition),
		ChangeoverPairedStaging:        Ptr(c.ChangeoverPairedStaging),
		RefillBy:                       Ptr(c.RefillBy.OrDefault()),
		KeyRoute:                       Ptr(nonNilStrings(c.KeyRoute)),
		KeyTask:                        Ptr(c.KeyTask),
		AutoConfirm:                    c.AutoConfirm,
		LinesideSoftThreshold:          c.LinesideSoftThreshold,
		ReuseCompatibleBins:            c.ReuseCompatibleBins,
		AutoPush:                       c.AutoPush,
		AutoReorder:                    Ptr(c.AutoReorder),
		KeepStagedNode:                 Ptr(c.KeepStagedNode),
		Sequence:                       Ptr(c.Sequence),
		Source:                         c.Source,
		CalledBy:                       c.CalledBy,
		SourcePresetID:                 clonePtr(c.SourcePresetID),
		SourcePresetVersion:            clonePtr(c.SourcePresetVersion),
	}
}

// MaterializeClaim is the claim the store would hold after UpsertClaim(in):
// an UPDATE of prior when there is one, an INSERT otherwise. It is the model
// of the store's write, in memory, so a draft flow can be planned before it
// is written; the real INSERT and UPDATE are held to it on the plant
// fixtures. What it cannot know, a fresh row's id and, when the input is
// silent about it, its sequence (the store assigns the next free slot), stays
// zero; created_at and updated_at are not written.
// PIN: TestFlowRoundTrip_StoreAgreesWithTheModel.
func MaterializeClaim(in NodeClaimInput, prior *NodeClaim) NodeClaim {
	var c NodeClaim
	if prior != nil {
		c = *prior
	} else {
		c.ChangeoverCarryoverDisposition = CarryoverReplace
		c.RefillBy = protocol.RefillByClearingRobot
	}
	if in.StyleID != 0 {
		c.StyleID = in.StyleID
	}
	// The unconditional columns, with the store's own normalisation.
	c.CoreNodeName = in.CoreNodeName
	c.Role = protocol.ClaimRoleConsume
	if in.Role == protocol.ClaimRoleProduce {
		c.Role = protocol.ClaimRoleProduce
	}
	c.SwapMode = in.SwapMode
	c.PayloadCode = in.PayloadCode
	// UOPCapacity is not modelled: the store does not write it, a read
	// resolves it from the payload catalog, and a pure model has no catalog
	// (it would be wrong exactly where the composer just changed the part).
	c.ReorderPoint = in.ReorderPoint
	c.InboundStaging = in.InboundStaging
	c.OutboundStaging = in.OutboundStaging
	c.InboundSource = in.InboundSource
	c.OutboundDestination = in.OutboundDestination
	c.PartialDestination = in.PartialDestination
	c.AllowedPayloadCodes = cloneStrings(in.AllowedPayloadCodes)
	// The paired position as the save stores it: none on a mode that names
	// none.
	c.PairedCoreNode = in.SavedPair()
	// A loader's deliveries auto-confirm whatever the claim says: a forklift
	// window has nobody at a screen to confirm one. Asked by name
	// (TestLoaderQuestionHasOneDerivationPoint).
	c.AutoConfirm = in.AutoConfirm || in.IsLoaderNode()
	c.LinesideSoftThreshold = in.LinesideSoftThreshold
	c.ReuseCompatibleBins, c.AutoPush, c.StrictPack = in.ReuseCompatibleBins, in.AutoPush, in.StrictPack
	c.PackTolerancePct, c.HoldLimit = in.PackTolerancePct, in.HoldLimit
	// The pointer-gated columns: spoken or left alone.
	if in.AutoReorder != nil {
		c.AutoReorder = *in.AutoReorder
	}
	if in.KeepStagedNode != nil {
		c.KeepStagedNode = *in.KeepStagedNode
	}
	if in.Sequence != nil && (prior != nil || *in.Sequence > 0) {
		c.Sequence = *in.Sequence
	}
	if in.RefillBy != nil {
		c.RefillBy = *in.RefillBy
	}
	if in.ChangeoverEvacNodes != nil {
		c.ChangeoverEvacNodes = cloneStrings(*in.ChangeoverEvacNodes)
	}
	if in.ChangeoverCarryoverDisposition != nil {
		c.ChangeoverCarryoverDisposition = *in.ChangeoverCarryoverDisposition
		if prior == nil && c.ChangeoverCarryoverDisposition == "" {
			c.ChangeoverCarryoverDisposition = CarryoverReplace
		}
	}
	if in.ChangeoverPairedStaging != nil {
		c.ChangeoverPairedStaging = *in.ChangeoverPairedStaging
	}
	if in.KeyRoute != nil {
		c.KeyRoute = cloneStrings(*in.KeyRoute)
	}
	if in.KeyTask != nil {
		c.KeyTask = *in.KeyTask
	}
	if in.SourcePresetID != nil {
		c.SourcePresetID = clonePtr(in.SourcePresetID)
	}
	if in.SourcePresetVersion != nil {
		c.SourcePresetVersion = clonePtr(in.SourcePresetVersion)
	}
	// Attribution: always written; an empty source reads as admin.
	c.Source = in.Source
	if c.Source == "" {
		c.Source = ClaimSourceAdmin
	}
	c.CalledBy = in.CalledBy
	c.RetiredAt = nil
	return c
}

// cloneStrings copies a list, reading an empty one as nil — the store holds
// an empty list as "" and reads it back as nil, so nil is the canonical empty.
func cloneStrings(s []string) []string {
	if len(s) == 0 {
		return nil
	}
	return append([]string(nil), s...)
}

// nonNilStrings is cloneStrings for a value that is SPOKEN: a pointer to an
// empty list still says "clear it", so the list must not be nil.
func nonNilStrings(s []string) []string {
	if len(s) == 0 {
		return []string{}
	}
	return append([]string(nil), s...)
}

func clonePtr[T any](p *T) *T {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}
