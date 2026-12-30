package domain

import (
	"encoding/json"
	"time"

	"shingo/protocol"
	"shingoedge/release"
)

// NodeBinState is Core's bin at a node, from its row in the bins table, folded
// into a StationNodeView: what is loaded, whether it holds parts, whether the
// manifest has been confirmed.
type NodeBinState struct {
	BinID int64 `json:"bin_id,omitempty"`
	// Epoch is the bin's load (protocol.NodeBinsRow.Epoch), which the page sends
	// with the bin when a button acts on it (operator-board-model.js binSeen).
	Epoch       int64  `json:"epoch,omitempty"`
	BinLabel    string `json:"bin_label,omitempty"`
	BinTypeCode string `json:"bin_type_code,omitempty"`
	// Bare is Core's bin_types.bare for the carrier: it holds no container. The
	// board draws it as no bin, and its panel sends it on, or at a stage 2 puts an
	// empty or a partial on it (operator-board-model.js, push-empty).
	Bare              bool    `json:"bare,omitempty"`
	PayloadCode       string  `json:"payload_code,omitempty"`
	UOPRemaining      int     `json:"uop_remaining"`
	Manifest          *string `json:"manifest,omitempty"`
	ManifestConfirmed bool    `json:"manifest_confirmed"`
	Occupied          bool    `json:"occupied"`
	// UOPCapacity, HeldSince and HeldFor are Core's (protocol.NodeBinsRow):
	// the board labels a carrier PARTIAL from the count and the capacity, and
	// a held one with its line and when it entered its home.
	UOPCapacity int    `json:"uop_capacity,omitempty"`
	HeldSince   string `json:"held_since,omitempty"`
	HeldFor     string `json:"held_for,omitempty"`
	// Stocked and Partial are the row's (protocol.NodeBinsRow): the bin holds
	// parts, and fewer than its part's capacity. The Production page sets both,
	// and its bin modal shows them in place of a count. The station view sets
	// Partial only: its JSON carries its own stocked (stationBinState).
	Stocked *bool `json:"stocked,omitempty"`
	Partial bool  `json:"partial,omitempty"`
	// LockedAt is the bin hold's lock timestamp (RFC 3339): the loaded cart
	// waits for the operator's push until then. Empty is not held.
	LockedAt string `json:"locked_at,omitempty"`
}

// CurtainPoint is one curtained node's interlock settings, as the view
// build hands them to the render stamp. SafeValue nil is "polarity not
// chosen", which the stamp renders as held, as the gate refuses it.
type CurtainPoint struct {
	Node      string
	PLCName   string
	TagName   string
	SafeValue *bool
}

// StationNodeView is the per-node section of an OperatorStationView —
// pairs the persisted process Node and its RuntimeState with the
// claim-and-orders context needed for the HMI's node tile, plus the
// release sentence, a line in the tile's panel when a leg has one.
type StationNodeView struct {
	Node    Node          `json:"node"`
	Runtime *RuntimeState `json:"runtime,omitempty"`
	// BinRatio is the UOP ratio of the bin bound here when it is another part
	// than the claim's and reads at another ratio (StationService.stampBinParts);
	// absent otherwise, where the claim's pieces_per_cycle is the bin's.
	BinRatio int `json:"bin_ratio,omitempty"`
	// BinPart is the part of the bin bound here when it is another part than
	// the claim's (RuntimeState.SeatPart, StationService.stampBinParts), what
	// the tile names in place of the claim's part (Part); absent otherwise.
	BinPart string `json:"bin_part,omitempty"`
	// ActiveClaim is the claim the node answers to. On a loader tile it is the
	// loader's synthesised claim, kept on the Go tile for the engine and the
	// Production page's template; the station's JSON leaves it off a loader
	// tile (MarshalJSON), where the board reads Loader instead.
	ActiveClaim *NodeClaim `json:"active_claim,omitempty"`
	// Loader is the Core loader this node is a window or position of, as the
	// board reads it. Nil on every other tile; its presence is what makes a
	// tile a loader tile. PIN: TestStationView_ModelReadsAreWireKeys.
	Loader         *TileLoader `json:"loader,omitempty"`
	TargetClaim    *NodeClaim  `json:"target_claim,omitempty"`
	ChangeoverTask *NodeTask   `json:"changeover_task,omitempty"`
	// ChangeoverDone is whether ChangeoverTask has finished its work
	// (NodeTaskState.IsTerminal for its situation, the cutover gate's own
	// answer); the station footer counts it.
	// PIN: TestBuildView_ChangeoverDoneIsTheGatesAnswer
	ChangeoverDone bool    `json:"changeover_done,omitempty"`
	Orders         []Order `json:"orders"`
	// BinState is Core's bin at the node. The Production page marshals it
	// whole and shows whether it holds parts (Stocked, Partial); the station's
	// JSON carries its own shape (stationBinState: stocked in place of the count).
	BinState *NodeBinState `json:"bin_state,omitempty"`
	// BinStocked is whether the bin holds stock: the node-bins row's Stocked
	// (Core's domain.Bin.Stocked, the one spelling of "counted to nothing"),
	// set with BinState by StationService.StampBins from the Edge's copy of the
	// feed, which carries that and no count (BinState.UOPRemaining is 0 but for
	// a held partial's; the HTTP read that also served one is gone). Nil reads
	// as not stocked: the Edge never recomputes the fact from a count. Not
	// serialised: the station's JSON carries it as bin_state.stocked.
	BinStocked *bool `json:"-"`
	// BinTotes are the cart's tote numbers from its node-bins row (the Edge's
	// copy of the feed): nil when the row carried neither. Not serialised: the
	// station's JSON carries them on bin_state, and NodeBinState, which the
	// Production page marshals whole, carries none.
	BinTotes *BinTotes `json:"-"`
	// BinDisplayUOP is the carrier's count from its node-bins row
	// (protocol.NodeBinsRow.DisplayUOP): as of the row's last push, for the
	// board to show beside the part and for nothing to decide on. Nil when the
	// row carried none (an older Core, or a carrier with no part). Not
	// serialised: the station's JSON carries it as bin_state.display_uop.
	BinDisplayUOP *int `json:"-"`
	// Assignment is what the cart at this window is asked to go back as, from
	// the group line of the Edge's copy of Core's node-bins feed: a bin type,
	// and for a type with layer wants a height of it. Nil on every other tile,
	// and on a Core that sends no group lines. Stamped by
	// StationService.StampBins.
	Assignment *TileAssignment `json:"assignment,omitempty"`
	// SwapReady is true when both tracked orders for a two-robot swap are
	// in "staged" status — i.e. both robots are holding at their wait
	// points and a single coordinated release can move both forward.
	// Non-two-robot nodes always report false.
	SwapReady bool `json:"swap_ready"`
	// ReleasesAsPair is true when this node's swap pair is released as ONE —
	// the /release-staged path — rather than leg by leg (store.ReleasesAsPair).
	// The board's pair-wait arm keys on it together with the order graph, so it
	// reads a property the server declares instead of a mode name: sequential
	// and single_robot link their legs too, and release them one at a time.
	ReleasesAsPair bool `json:"releases_as_pair"`
	// ReleaseShort is true when a station's RELEASE of this node's bin, at the
	// seat's count now, would ship it short: the claim the bin is counted under
	// (service.CountClaim) is strict, the bin is short of its pack, and outside
	// that claim's pack tolerance (NodeClaim.ReleaseShort, the helper the
	// release's declaration reads).
	// The produce RELEASE button reads RELEASE SHORT then, so the operator can
	// wait for the pack. Omitted when false, which is every other tile.
	ReleaseShort bool `json:"release_short,omitempty"`
	// ReleasePurposes are the decisions this node owes, one per purpose a live
	// leg stands at or heads to: the board renders one RELEASE per
	// purpose, enabled when Ready (a leg parked at a station wait of it).
	// Built from the order rows the view already holds.
	ReleasePurposes []ReleasePurpose `json:"release_purposes,omitempty"`
	// ReleaseOffers are what the tile's other releases offer, decided by
	// release.OfferFor from the same rows (service.ReleaseOffers): "pair"
	// for the pair released as one, and each live leg's order ID for its
	// own RELEASE. The page renders an offer and decides nothing of it.
	ReleaseOffers map[string]release.Offer `json:"release_offers,omitempty"`
	// ReleaseRefused is why nothing at the node is offered RELEASE, in the
	// words its door refuses a tap with: its changeover is being cancelled
	// (release.ErrChangeoverCancelling), or is still clearing the robots there
	// (release.OldOrderAt). The card greys a staged leg's RELEASE with it
	// (operator-modal.js cellCardAction). Omitted when "".
	ReleaseRefused string `json:"release_refused,omitempty"`
	// StartRefused is the sentence of a START Core refused, for some minutes
	// after it, on the nodes that START would have changed
	// (Changeover.StartRefused). The panel's notice line. Omitted when "".
	StartRefused string `json:"start_refused,omitempty"`
	// CoreWait is set while an order working this node's line has been sent and
	// Core has not taken it (Order.AwaitsCore): the card's button says so, and
	// whether CANCEL can call it off. Decided by the engine, which answers the
	// CANCEL and a second REQUEST from the same reading (engine coreWaitAt).
	// Nil otherwise, and on a loader tile.
	CoreWait *CoreWait `json:"core_wait,omitempty"`
	// CurtainOK is the FG light-curtain interlock's render half, read from
	// the PLC poll cache, never WarLink directly: the button is UX, the gate
	// at the click is the interlock. Nil (absent) when none of CurtainPoints
	// is curtained. False greys the RELEASE button: some curtained node does
	// not read its release value in the cache, or the cache has no value for
	// it (the gate refuses fail-closed, so the button must not promise). True
	// leaves the button normal.
	CurtainOK *bool `json:"curtain_ok,omitempty"`
	// CurtainPoints are the curtained nodes this tile's release sends a robot
	// into: the tile's own node and the paired positions of its configured
	// claim, those with the interlock on. Resolved by the view build from
	// node rows it already holds; the www layer turns them into CurtainOK
	// from the tag cache. Not serialised: the board reads CurtainOK.
	CurtainPoints []CurtainPoint `json:"-"`

	// ChildOfNode is set when this tile is rendered on a station only because
	// the node it EXTENDS lives here — a press-index position with no
	// operator_station_id of its own, shown under its press. Carries the
	// owning node's display name.
	//
	// Load-bearing for the UI, not decoration: a child tile must NOT offer a
	// release button. The position owns no task and no order, so there is nothing
	// to release; a button there would either no-op or, worse, release the
	// parent's work from a tile that does not represent it. Empty on ordinary
	// tiles.
	ChildOfNode string `json:"child_of_node,omitempty"`
	// LinesideActive is the node's active piles: pulled parts that drain
	// before the bin until the node's cutover. Rendered as the "active
	// lineside bar" beneath the node fill-bar.
	LinesideActive []LinesideBucket `json:"lineside_active,omitempty"`
	// LinesideStranded is the node's stranded piles: what active piles had
	// left at a cutover. A count anomaly, not parts on the bench (operators
	// run out what they pull), so it never drains or counts. Rendered as chips
	// labelled "count anomaly at cutover".
	LinesideStranded []LinesideBucket `json:"lineside_stranded,omitempty"`
	// ReleasePress is the same of the RELEASE of every live leg at the node
	// (service.releasePress): held, with what it waits for, or refused or handed
	// back by Core. nil when no leg has one.
	ReleasePress *TilePress `json:"release_press,omitempty"`
	// KeepStagedNote is the keep-staged keeper's reason at this line: who held
	// it, or what it waits for, a line in the tile's panel, verbatim. Empty when
	// there is nothing to say, and when SpotBlocked says it. KeepStagedChip is
	// how it stands in one word (KeepStagedChip); KeepStagedRestart: the hold is
	// a row's (KeeperHeld.Restartable), so the panel offers RESTART beside it.
	KeepStagedNote    string `json:"keep_staged_note,omitempty"`
	KeepStagedChip    string `json:"keep_staged_chip,omitempty"`
	KeepStagedRestart bool   `json:"keep_staged_restart,omitempty"`
	// SpotBlocked is a bin on the line's spot that stays until a person moves it
	// (BlockedSpot): the tile is red on it, and the panel says which bin, which
	// spot and why. Absent for none.
	SpotBlocked *SpotBlocked `json:"spot_blocked,omitempty"`
	// Press is what the tile says of the last LOAD, CLEAR, PUSH or count here
	// that Core has not answered, or refused. Omitted for neither.
	Press *TilePress `json:"press,omitempty"`
	// RequestPress is the same of the last REQUEST EMPTY or REQUEST FULL made at
	// this window. It is beside Press: the bin here can still be loaded or sent.
	RequestPress *TilePress `json:"request_press,omitempty"`
	// AskPending is the sentence for an unloader window whose unloader has a
	// full (U1) asked of Core and not yet answered: the ask went without
	// waiting, from a release or the window's own taps, and Core's answer clears
	// it. The loader board renders it as the window card's note, verbatim. Empty
	// when no ask is out.
	AskPending string `json:"ask_pending,omitempty"`
	// CountWaits is the sentence for a sequential position the line has moved
	// onto before its bin arrived: "The line is on <node> and no bin has
	// landed." Its strokes are logged until one does. Empty otherwise.
	CountWaits string `json:"count_waits,omitempty"`
	// AutoReorderHold and AutoReorderNote are what holds this position's
	// automatic ask, decided by AutoReorderHeld, the decider the demand sweep
	// reads, from the runtime row, the line's switch and the claim the view
	// already holds: the kind, and the reason with the level it asks at
	// (ReorderPointNote), a line in the tile's panel, verbatim. Empty when
	// nothing holds it. The kind is not serialised: the board reads the chip.
	AutoReorderHold KeeperHold `json:"-"`
	AutoReorderNote string     `json:"auto_reorder_note,omitempty"`
	// AutoReorderChip is how the held ask stands in one word, "off" or "paused"
	// (KeeperChip). Empty when nothing holds, and for the line's switch where the
	// board's header carries it. AutoReorderRestart: the hold is a row's
	// (KeeperHeld.Restartable), so the panel offers RESTART beside it.
	AutoReorderChip    string `json:"auto_reorder_chip,omitempty"`
	AutoReorderRestart bool   `json:"auto_reorder_restart,omitempty"`
	// ContainmentReleaseTarget marks this node as a QUALITY CONTAINMENT
	// position, some producing claim's containment destination, and carries that
	// claim's OutboundDestination: where a bin verified good is released to. The
	// position itself carries no claim (it stays inert to demand and sourcing), so
	// this stamp is how the tile knows what the spot is. Claims that disagree about
	// the outbound (two producers, two FG drops) leave it empty: a tile with no
	// action is the safe rendering of a config problem.
	// POSSIBLY DEAD: quality containment. Nothing starts it until a claim names a containment destination.
	ContainmentReleaseTarget string `json:"containment_release_target,omitempty"`
	// ContainmentHoldAt is when the hold on the bin of such a position was put on
	// (protocol.ContainmentBin.HoldAt), absent for none: the page's Verify Good
	// sends it with the bin, so Core ends that hold and no later one.
	// POSSIBLY DEAD: quality containment. Nothing starts it until a claim names a containment destination.
	ContainmentHoldAt *time.Time `json:"containment_hold_at,omitempty"`
	// ContainmentFlagged is the FLAG's presence on the floor: the bin on this
	// tile carries a payload whose containment flag is ACTIVE on Core, so its
	// next FG-bound delivery diverts automatically. Rendered as a chip — an
	// operator watching the tile sees the state and the coming divert instead
	// of being surprised by a robot heading somewhere unexpected. Empty/false
	// on everything else.
	// POSSIBLY DEAD: quality containment. Nothing starts it until a claim names a containment destination.
	ContainmentFlagged bool `json:"containment_flagged,omitempty"`
	// BufferPartial names the buffer spot a clear of this home would bring
	// home: set on a dedicated home holding a stocked bin of its part when a
	// spot of its loader's buffer holds a partial of the same part (below its
	// capacity), the first such spot in the plant's order. The board draws its
	// Clear partials card from it, naming that spot. Stamped by
	// StationService.StampBins.
	// PIN: TestStationView_BinsStampedFromTheCopy.
	BufferPartial *BufferPartial `json:"buffer_partial,omitempty"`
	// SupplyRefusals maps a payload code to the loader operator's standing
	// statement that they cannot fill the call on that card, keyed as the card
	// is: (this node, that payload). Populated for loader tiles on both
	// layouts: a shared window's payload card and a dedicated home's position
	// card reach the same key. With a refusal the card renders red, unpulsed:
	// the hue of the unanswered QUEUED state, the pulse dropped to say
	// "answered", a channel the status palette does not otherwise use.
	SupplyRefusals map[string]SupplyRefusal `json:"supply_refusals,omitempty"`
	// SupplyRefusedForMe is set on a cell node when a loader operator has said
	// they cannot fill a part this cell has an outstanding call for: a call and
	// the part, the predicate the supplier's endpoint holds before accepting
	// the refusal, so one rule serves both ends. It does not read
	// inbound_source, which may name a node group and would go silent where it
	// cannot resolve, and it does not wait for the cell to run low: material is
	// called before it runs out, and a cell with a call open and stock left is
	// when a person still has room to change over on their own terms.
	SupplyRefusedForMe *CellSupplyRefusal `json:"supply_refused_for_me,omitempty"`
	// SendBack is SEND BACK's line on a tote press's core position, decided
	// in Go (SendBackLine) and rendered by the board, which spells no rule.
	// Nil when the line is absent. Stamped by StationService.StampBins from
	// SendBackFacts and the bins copy's rows for the outside and the core.
	SendBack *SendBack `json:"send_back,omitempty"`
	// SendBackFacts is the line's facts from the board's rows (the view
	// build), nil on a tile that is no fed produce press. Not serialised.
	SendBackFacts *SendBackFacts `json:"-"`
}

// CellSupplyRefusal is a refusal as the CUSTOMER sees it — the same fact as
// SupplyRefusal plus the window that said it, because the cell's sentence names
// a place the loader's does not need to.
type CellSupplyRefusal struct {
	LoaderNode  string    `json:"loader_node"`
	PayloadCode string    `json:"payload_code"`
	RefusedAt   time.Time `json:"refused_at"`
	RefusedBy   string    `json:"refused_by,omitempty"`
	// Answered false is what fires the modal. It is a STATE, not a schedule:
	// there is no interval to invent because the question stops being asked the
	// moment it is answered, and the answer is durable so it is never asked twice.
	Answered  bool   `json:"answered"`
	AckChoice string `json:"ack_choice,omitempty"`
}

// SupplyRefusal is one card's open refusal as the HMI sees it.
//
// Deliberately not the store row: the board needs what to render, not the
// storage shape. Answered is precomputed because "refused" and "refused and
// answered" are different card states and the render layer must not have to
// infer the second from a nullable timestamp.
type SupplyRefusal struct {
	RefusedAt time.Time `json:"refused_at"`
	// RefusedBy is the station name, not a person — the loader board carries no
	// operator identity. Rendered as attribution because a human said it, and
	// station-level is the honest granularity available.
	RefusedBy string `json:"refused_by,omitempty"`
	// Answered is false while the cell has been told and has not replied. That
	// state is the one worth surfacing: it is the original complaint — the
	// information exists and nobody has acted on it.
	Answered  bool   `json:"answered"`
	AckChoice string `json:"ack_choice,omitempty"`
}

// OperatorStationView is the top-level shape rendered by the operator
// HMI for a single Station. Composes the persisted Station + Process
// state with the active/target style, the in-flight Changeover (if
// any), and the StationNodeView per process node.
type OperatorStationView struct {
	Station          Station           `json:"station"`
	Process          Process           `json:"process"`
	CurrentStyle     *Style            `json:"current_style,omitempty"`
	TargetStyle      *Style            `json:"target_style,omitempty"`
	AvailableStyles  []Style           `json:"available_styles,omitempty"`
	ActiveChangeover *Changeover       `json:"active_changeover,omitempty"`
	Nodes            []StationNodeView `json:"nodes"`
	// AutoReorderSwitch is the line's auto-reorder switch as the board's
	// header draws it: nil unless Processes shows it on the station
	// (Process.AutoReorderSwitchHMI). The board posts its flip to
	// /operator-stations/{id}/auto-reorder.
	AutoReorderSwitch *StationAutoReorderSwitch `json:"auto_reorder_switch,omitempty"`
	// CellVersion is the cell picture's version; the picture itself is not on
	// the poll. The page fetches it from GET …/cell when this string stops
	// matching the version on the picture it holds (CellPictureVersion says
	// why it is derived and from what).
	CellVersion string `json:"cell_version,omitempty"`
	// Composer is the picker's block of the Flow Composer's read (ComposerData;
	// the rest is the composer's own fetch). Present on every station,
	// because the changeover screen is on every station: the
	// flow_composer_enabled gate on Process ("HMI setup") decides whether it
	// offers setting a style up or only the ones already made.
	Composer *ComposerData `json:"composer,omitempty"`
	// Serves is what the board's loaders serve: one row per served cell's
	// claim and part, of the board's role (consume rows where a loader fills
	// cells, produce rows where an unloader empties them). Nil, so absent, on a
	// board with no loader tile or when the read failed; empty, so [], when it
	// was read and nothing is served. The board draws each served cell's coverage
	// from it: its cells row, which parts run, and a Load card's colour and
	// reason (operator-board-model.js coverage). Built by StationService.servedRows.
	Serves []ServedRow `json:"serves,omitzero"`
	// StageTwoBanner is the running banner's chips for a stage-2 board: the
	// lines that source from its stage 2, one per line and running bin type.
	// Nil, so absent, on a board with no stage-2 tile or when no line sources
	// from it. Built by StationService.servedRows.
	StageTwoBanner []StageTwoBannerRow `json:"stage_two_banner,omitempty"`
	// Family is Core's carrier family per bin type (NodeListResponse.Family), on a board
	// where some tile offers carriers. The CLEAR panels compare it to keep only the
	// choices of the cart's family (operator-board-model.js clearChoices). Absent
	// from a Core that sends none, and the panels then do not filter.
	Family map[string]string `json:"family,omitempty"`
	// LoadTemplates is, per part the board's load modal can open on (a loader
	// tile's parts; a stage 2's partial and full parts), the part's load
	// template from the Edge's copy of Core's catalog: its UOP capacity, which
	// the modal's count starts at, and its template lines, which it shows. The
	// modal opens from it with no request; the LOAD sends the part and the
	// count, and the Edge builds the manifest from the same copy
	// (engine Engine.loadManifest). Absent on a board with no loader tile; a
	// part the copy has no row for is absent from it, and the modal then asks
	// GET /api/payload/{code}/manifest. Built by
	// StationService.loadTemplatesForBoard, from memory between catalog writes.
	LoadTemplates map[string]LoadTemplate `json:"load_templates,omitempty"`
	// Empties is what the outbound group of the board's unloader holds:
	// per bin type, the empties standing in it, and the group's open spots.
	// Absent on a board with no such loader, for a stage-1 unloader (its group
	// is stage 2's windows, not an empties source), and when the bins could
	// not be read. Stamped by StationService.StampBins.
	Empties *Empties `json:"empties,omitempty"`
	// Bins says whether this view's bins are known: false while the Edge holds
	// no copy of Core's node-bins feed from a Core that serves it, or when the
	// read over HTTP failed. With it false an absent bin_state means nothing.
	// AsOf is set when the held copy is old (corecopy.CurrentAt); the copy is
	// drawn all the same. Absent where the view was built with no bins stamp.
	// Stamped by www stampStationBins.
	Bins *BinsKnown `json:"bins,omitempty"`
	// Containment is set, known false, only while containment is not known: the
	// Edge has containment claims, Core speaks feeds and no copy of its
	// containment feed is held yet, so no tile's chip or release target could
	// be stamped. Absent otherwise. The station's sign says it. Stamped by www
	// apiGetOperatorStationView.
	// PIN: TestStationView_SaysWhenContainmentIsNotKnown.
	// POSSIBLY DEAD: quality containment. Nothing starts it until a claim names a containment destination.
	Containment *ContainmentKnown `json:"containment,omitempty"`
	// Catalog says when the Edge's copy of Core's payload catalog (each
	// part's capacity and manifest lines; the load modal reads them) is old:
	// set with AsOf when the held copy is old (corecopy.CurrentAt), known false
	// only while Core speaks feeds and no copy is held at all. Absent
	// otherwise. The station's sign says it.
	// Stamped by www stampStationCatalog.
	// PIN: TestStationCatalog_SaysAsOfAndNotKnown.
	Catalog *CatalogKnown `json:"catalog,omitempty"`
}

// LoadTemplate is one part's load template, in the shape the manifest read
// (GET /api/payload/{code}/manifest) answers, so the modal reads either the
// same way: the catalog's UOP capacity and its template lines
// (catalog.CatalogEntry.TemplateLines).
type LoadTemplate struct {
	UOPCapacity int                     `json:"uop_capacity"`
	Items       []protocol.ManifestItem `json:"items"`
}

// CatalogKnown is whether a view's payload catalog is known, and when it was
// last current when that is long enough ago to say.
type CatalogKnown struct {
	Known bool       `json:"known"`
	AsOf  *time.Time `json:"as_of,omitempty"`
}

// ContainmentKnown is whether a view's containment is known.
// POSSIBLY DEAD: quality containment. Nothing starts it until a claim names a containment destination.
type ContainmentKnown struct {
	Known bool `json:"known"`
}

// BinTotes are a cart's tote numbers: the totes standing on it and the totes
// a layer of its type holds. Nil is unknown; 0 totes is tops & bottoms.
type BinTotes struct {
	TotesOnCart   *int
	TotesPerLayer *int
}

// TileAssignment is what a window's cart is asked to go back as: a bin type,
// and a height in layers for a type with layer wants (nil: the type, any
// height).
type TileAssignment struct {
	BinType string `json:"bin_type"`
	Layers  *int   `json:"layers,omitempty"`
	// Group is the group the choice is for when Core says so: a source of the kanban
	// the unloader sends to. Words for the card; the Edge routes nothing on it.
	Group string `json:"group,omitempty"`
	// NoneShort says no group is short of this cart: nothing is lit.
	NoneShort bool `json:"none_short,omitempty"`
}

// BinsKnown is whether a view's bins are known (a copy held and this process
// acked by Core), whether the doors wait on Core over them, and as of when.
type BinsKnown struct {
	Known bool `json:"known"`
	// Waiting is the doors refusing on the copy until Core answers (the
	// decision rule, engine.NodeBinsState.Why): the sign says "Core has not
	// answered", never "Live".
	Waiting bool       `json:"waiting,omitempty"`
	AsOf    *time.Time `json:"as_of,omitempty"`
}

// BufferPartial is the buffer spot holding the partial a home's clear would
// bring home.
type BufferPartial struct {
	Node string `json:"node"`
}

// The states of a buffer spot, as a loader's buffer strip draws them
// (StationService.StampBins decides them).
const (
	// SpotPartial: a partial stands there, a bin holding parts of a part
	// below the part's capacity (Core's Partial).
	SpotPartial = "partial"
	// SpotFull: a bin holding parts of a part at or over the part's capacity
	// stands there, or of a part with no capacity. Not a partial: no home's
	// clear brings it home.
	SpotFull = "full"
	// SpotEmpty: an emptied bin stands there (occupied, no part, not
	// stocked), or a home's clear is in flight to the spot: its emptied
	// carrier is on the way, and the glass draws the spot as coming from the
	// home's orders, where the clear's move of the empty stands.
	SpotEmpty = "empty"
	// SpotOpen: nothing stands there.
	SpotOpen = "open"
	// SpotUnknown: the board cannot place what stands there (a part that is
	// not stocked, or a stocked bin with no part), or the spot was not read.
	SpotUnknown = "unknown"
)

// BufferSpot is one buffer spot of a dedicated loader and what stands there.
type BufferSpot struct {
	Node  string `json:"node"`
	State string `json:"state"`
}

// Empties is an unloader's (consume, or a stage 2) outbound group as the
// board reads it.
type Empties struct {
	// Group is the outbound group's name.
	Group string       `json:"group"`
	Rows  []EmptiesRow `json:"rows"`
}

// EmptiesRow is one bin type's line: the empties of the type standing in the
// group, and the group's open spots (one count for the group, on every row).
type EmptiesRow struct {
	BinType string `json:"bin_type"`
	// Layers is set on a height's row: the empties of the type standing at
	// exactly that many layers (totes_on_cart = layers x totes_per_layer).
	// Nil on the type's row.
	Layers *int `json:"layers,omitempty"`
	Have   int  `json:"have"`
	// Want is the group's want of the type, or of the height on a height's
	// row, from the group line of the Edge's copy of Core's node-bins feed.
	// Nil where the group wants none, and on a Core that sends no group lines.
	Want  *int `json:"want,omitempty"`
	Spots int  `json:"spots"`
}

// TileLoader is a loader tile's facts as the board reads them: the Core
// loader the node belongs to, at this node. It replaces the synthesised claim
// on the station's JSON and the loader fields that used to ride beside it.
type TileLoader struct {
	// Role is Core's: produce (a loader filling cells) or consume (an
	// unloader emptying them).
	Role string `json:"role"`
	// Layout is Core's: shared_window or dedicated_positions.
	Layout string `json:"layout"`
	// Replenishment is Core's: operator (a person stages it) or threshold.
	Replenishment string `json:"replenishment"`
	// OutboundDest is where the loader's bins go; blank when Core names none.
	OutboundDest string `json:"outbound_dest"`
	// Parts are the parts loadable at this node: the loader's set on a shared
	// window, the position's own part at a dedicated home, none at a buffer.
	Parts []TileLoaderPart `json:"parts"`
	// Carriers are the bin types an unloader's CLEAR panels offer for this
	// node's parts, from Core's payload-to-bin-type catalog. An unloader's
	// window only: consume, or a stage 2 (TakesBare) whatever its role.
	Carriers []string `json:"carriers,omitempty"`
	// LeavesBare marks a stage-1 window of a two-stage unloader: its CLEAR is
	// one tap, "Full off", with no type.
	LeavesBare bool `json:"leaves_bare"`
	// TakesBare marks a stage-2 window of a two-stage unloader (its loader's
	// TakesBare): the board draws it as an unloader's window whatever Role
	// says, and offers nothing that asks a carrier into it.
	TakesBare bool `json:"takes_bare"`
	// The stage-2 bare cart's card, from Loader.StageTwoParts: the lines that
	// source from this stage 2. StageTwoSide says which they are (produce,
	// consume, mixed) and so which of EMPTY ON and FULL ON the card offers;
	// PartialParts is every part they take (PARTIAL ON), FullParts the consume
	// lines' (FULL ON, the count defaulting to the pack). Stamped by the served
	// pass (StationService.servedRows) from the claims it reads; absent on any
	// other tile, and when no line sources from here.
	StageTwoSide string   `json:"stage_two_side,omitempty"`
	PartialParts []string `json:"partial_parts,omitempty"`
	FullParts    []string `json:"full_parts,omitempty"`
	// PulledDirectly marks a stage-2 window whose finished carts the process
	// pulls straight off it.
	PulledDirectly bool `json:"pulled_directly"`
	// TripOwed: the bin on this window owes a trip out and has none
	// (Loader.TripOwed), so the board says so and offers PUSH. Stamped with the
	// bins (StationService.StampBins).
	TripOwed bool `json:"trip_owed,omitempty"`
	// DwellMinutes is the hold's safety net, in minutes (CoreLoader.
	// DwellMinutes, owned by bin_loaders.dwell_minutes): the minutes a held
	// cart waits for its push before the timer releases it. The board's
	// countdown for a held cart reads this; zero there falls back to five.
	DwellMinutes int `json:"dwell_minutes,omitempty"`
	// BoardShowsAllParts is the Core-owned setting (Loader.BoardShowsAllParts):
	// the board lists every part the loader takes, not only what a running
	// style needs. It used to be read off the replenishment. Its sibling,
	// board_hides_idle, has no reader here: the board draws a card only for
	// work (boardModel), so there is no idle card to hide.
	BoardShowsAllParts bool `json:"board_shows_all_parts"`
	// NoClearPartials is the Core-owned setting (Loader.NoClearPartials): a
	// dedicated loader's Clear partials is off, so the board draws no buffer
	// section for it (the strip, its words and its cards) and offers no home
	// clear. Absent, the clear, on every other tile.
	NoClearPartials bool `json:"no_clear_partials,omitempty"`
	// Buffer is a dedicated loader's buffer spots in the plant's order (Core's
	// bin_loader_homes sort order), each with what stands there. Carried ONCE
	// per loader, on the tile of its first home on the board in that order;
	// absent on every other tile and on a loader with no buffer spot. Stamped
	// by StationService.StampBins (stripTile).
	Buffer []BufferSpot `json:"buffer,omitempty"`
}

// ActsAsUnloader is Loader.ActsAsUnloader read off the tile: role consume, or
// a stage-2 window whatever its role. Nil-safe: no loader is no unloader.
func (t *TileLoader) ActsAsUnloader() bool {
	return t != nil && ActsAsUnloader(LoaderRole(t.Role), t.TakesBare)
}

// TileLoaderPart is one part a loader tile can load.
type TileLoaderPart struct {
	Code string `json:"code"`
}

// ServedRow is one served cell's claim of one part, as the board reads it.
type ServedRow struct {
	// Cell is the served process's name.
	Cell string `json:"cell"`
	// Part is the payload code.
	Part string `json:"part"`
	// Role is the claim's role: consume (the cell uses the part) or produce
	// (the cell makes it).
	Role string `json:"role"`
	// Carriers are the bin types the Edge's copy of Core's catalog lists for
	// the part, in its order, for words; none when it lists none.
	Carriers []string `json:"carriers,omitempty"`
	// Rides are the bin types on the board (its tiles' bins, its empties'
	// rows) and the part's own carriers that the part may ride by Core's rule
	// (protocol.MayRide), stamped with the bins (StationService.StampBins);
	// none while the bins or Core's catalog are not known.
	Rides []string `json:"rides,omitempty"`
	// HaveUOP is the cell's count of the part at the node: the node's bin
	// when the bin holds this part, plus the active piles of this part. Nil
	// when the node's runtime could not be read; below 0 is overpack.
	HaveUOP *int `json:"have_uop"`
	// CapacityUOP is the claim's bin capacity.
	CapacityUOP int `json:"capacity_uop"`
	// Incoming is true for a row of the cell's target style.
	Incoming bool `json:"incoming"`
	// Node is the cell's position (the Core node name).
	Node          string `json:"node"`
	ProcessID     int64  `json:"process_id"`
	ProcessNodeID int64  `json:"process_node_id"`
	// ReorderUOP is the level the claim acts on (NodeClaim.DemandLevel).
	ReorderUOP int `json:"reorder_uop"`
	// Waiting is true while the cell waits on this part from outside: it has
	// an order for it queued with Core's reason (every row), or Core's sourcing
	// verdict for an incoming style lists it missing (incoming consume rows).
	// See StationService.markWaiting.
	Waiting bool `json:"waiting"`
}

// StageTwoBannerRow is one chip of the stage-2 running banner: the line and,
// in words, the bin types its running payload may ride ("KD-1 or TOTE-1"),
// and whether the line waits (a queued order parked at Core). Built in the
// served pass from the claims whose inbound source names the stage-2's
// windows or a group holding one. A chip of
// the incoming style (a changeover in flight) rides Incoming: the board shows
// it beside the running chips, and the banner's label reads the changeover.
type StageTwoBannerRow struct {
	Line     string `json:"line"`
	Carrier  string `json:"carrier"`
	Waiting  bool   `json:"waiting"`
	Incoming bool   `json:"incoming,omitempty"`
}

// stationBinState is a tile's bin as the station's JSON carries it:
// NodeBinState with Stocked in place of the count, and the cart's tote
// numbers. The board asks only whether a bin holds parts and whether fewer
// than its capacity, never how many (it shows the row's count, DisplayUOP, and
// decides nothing on it); the Production page marshals NodeBinState itself,
// with its Stocked and Partial. PIN: TestStationNodeView_JSONShape.
type stationBinState struct {
	BinID       int64  `json:"bin_id,omitempty"`
	Epoch       int64  `json:"epoch,omitempty"`
	BinLabel    string `json:"bin_label,omitempty"`
	BinTypeCode string `json:"bin_type_code,omitempty"`
	Bare        bool   `json:"bare,omitempty"`
	PayloadCode string `json:"payload_code,omitempty"`
	Stocked     bool   `json:"stocked"`
	// Partial is the row's (protocol.NodeBinsRow.Partial): parts, and fewer
	// than the part's capacity. A home holding a partial of its part offers
	// REPLACE PARTIAL (operator-board-model.js replacePartialPart).
	Partial           bool    `json:"partial,omitempty"`
	Manifest          *string `json:"manifest,omitempty"`
	ManifestConfirmed bool    `json:"manifest_confirmed"`
	Occupied          bool    `json:"occupied"`
	// UOPCapacity, HeldSince and HeldFor are NodeBinState's: the part's
	// capacity, so the board can say a carrier is partial from the tile's own
	// count (runtime.remaining_uop_cached), and a held partial's line and when it
	// entered its home. None of them ticks.
	UOPCapacity int    `json:"uop_capacity,omitempty"`
	HeldSince   string `json:"held_since,omitempty"`
	HeldFor     string `json:"held_for,omitempty"`
	// HeldUOP is Core's count of a HELD partial, the one count the board reads:
	// a carrier waiting in its partial home is drawn from by nothing, so its
	// count does not tick. 0 for every carrier that is not held.
	HeldUOP int `json:"held_uop,omitempty"`
	// LockedAt is the bin hold's lock timestamp (RFC 3339): the loaded cart
	// waits for the operator's push until then. Empty is not held.
	LockedAt string `json:"locked_at,omitempty"`
	// TotesOnCart and TotesPerLayer are the cart's tote numbers
	// (StationNodeView.BinTotes), absent when unknown.
	TotesOnCart   *int `json:"totes_on_cart,omitempty"`
	TotesPerLayer *int `json:"totes_per_layer,omitempty"`
	// DisplayUOP is the count the board shows on a window card
	// (StationNodeView.BinDisplayUOP): as of Core's last push of the row,
	// absent when the row carried none. The board decides nothing on it; what
	// it acts on stays stocked.
	DisplayUOP *int `json:"display_uop,omitempty"`
}

// stationOrder is a tile's order as the station's JSON carries it: the keys
// the glass reads and no other, robot_id among them for the robot panel
// (domain.Order has some forty; the board polls every tile's orders, which is
// why robot_id is omitted while empty). The Go tile keeps the whole Order for
// the engine and the Production page's template.
// PIN: TestStationView_OrderRowsCarryTheKeysTheGlassReads.
type stationOrder struct {
	ID             int64              `json:"id"`
	OrderType      protocol.OrderType `json:"order_type"`
	Status         protocol.Status    `json:"status"`
	PayloadCode    string             `json:"payload_code"`
	SourceNode     string             `json:"source_node"`
	DeliveryNode   string             `json:"delivery_node"`
	ETA            *string            `json:"eta"`
	AutoConfirm    bool               `json:"auto_confirm"`
	QueueReason    string             `json:"queue_reason"`
	QueueCode      string             `json:"queue_code"`
	SiblingOrderID *int64             `json:"sibling_order_id,omitempty"`
	LaneHeld       bool               `json:"lane_held"`
	Departed       bool               `json:"departed"`
	// Elsewhere: for another of the line's positions (Order.Elsewhere). Listed on
	// the card, and holding no button there. Absent while false.
	Elsewhere bool      `json:"elsewhere,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	// FaultLine is a faulted order's sentence — "Replanning", or "Fault · <the
	// fleet's reason> (<code>)" once Core's notice threshold has passed — built
	// by protocol.BuildFaultLine, the same builder Core's board and the Edge's
	// orders page use. "" for any other status. Without it the press reads a
	// faulted order as "ROBOT IN TRANSIT" for the whole grace window.
	FaultLine string `json:"fault_line"`
	// RobotID is the robot Core assigned (Order.RobotID), absent until there
	// is one. The robot panel reads it for whether an order has a robot at
	// all (operator-robot-panel.js robotOrders); the robot it draws is the one
	// the position stream names, since this one can be stale.
	RobotID string `json:"robot_id,omitempty"`
	// ReleaseSent: staged, and this station's release for the wait went out
	// (Order.ReleaseSent). The board drops RELEASE at the tap and says the
	// release was sent; the order stays staged until Core says its robot moves.
	// Absent while false.
	ReleaseSent bool `json:"release_sent,omitempty"`
	// ReleaseUnsettled: the release went out and Core holds it until the fleet
	// says whether it took it (Order.ReleaseUnsettled); the tile says
	// "Released" and the panel that it waits on the robot system. Absent while
	// false.
	ReleaseUnsettled bool `json:"release_unsettled,omitempty"`
	// ReleaseWaits: released here by a person, and the release waits to go
	// (Order.ReleaseWaits). The board drops RELEASE, the tile says "Released",
	// and ReleasePress what it waits on. Absent while false.
	ReleaseWaits bool `json:"release_waits,omitempty"`
	// SentHome: Core's changeover act sends the leg home with its bins
	// (Order.SentHome); the tile says "Robot going home". Absent while false.
	SentHome bool `json:"sent_home,omitempty"`
	// CancelSent: this station's cancel of the order is out and Core has not
	// answered (Order.CancelSent); the order keeps Core's status until Core's
	// word ends it, and the tile says "Cancel sent". Absent while false.
	CancelSent bool `json:"cancel_sent,omitempty"`
	// CancelRefused is Core's sentence when it answered that it cannot cancel
	// the order (Order.CancelRefused): the tile says "Not cancelled" and the
	// panel the sentence. Absent while "".
	CancelRefused string `json:"cancel_refused,omitempty"`
	// AwaitsCore: sent, and Core has not taken it (Order.AwaitsCore); the
	// tile and the panel say "Request sent" in place of the status.
	// Absent while false.
	AwaitsCore bool `json:"awaits_core,omitempty"`
	// Destination is the leg's final destination as the operator reads it:
	// delivery_node when Core named one, else read off the leg's own steps —
	// the first dropoff that is not this tile (an outbound leg's market drop),
	// or the last one when the leg ends here. A dropoff resolved from a node
	// group reads as the group with the concrete node in parens —
	// "SYN_MARKET (SMN_003)" — the group alone when only it is named. Empty
	// when neither the endpoints nor the steps say: the modal shows a dash,
	// never "the source", a word that tells an operator nothing.
	Destination string `json:"destination"`
	// DeliversHere says the leg ends at this tile: a dropoff here in the
	// steps, or delivery_node naming it. The board's inbound/outbound split
	// reads it, because a swap's two legs carry delivery_node blank on the
	// wire and would all read outbound without it.
	DeliversHere bool `json:"delivers_here"`
	// DeliversEmpty says the carrier this leg brings here was picked up as an
	// EMPTY (the pickup feeding its here-dropoff carried the empty flag): the
	// modal's inbound half reads "EMPTY CARRIER", not "NEW MATERIAL", off it.
	DeliversEmpty bool `json:"delivers_empty"`
	// Source is the leg's source as the operator reads it: source_node when
	// Core named one, else the steps' first pickup — "STUD from SYN_MARKET"
	// in the in-transit banner, where the endpoint column is often blank on
	// an Edge-authored leg. Empty when neither says; the banner drops the
	// from-clause rather than say "the source".
	Source string `json:"source"`
}

// TilePress is what a tile says of the last press there
// (StationNodeView.Press): that it waits for Core, or, Refused, that it was not
// done and why.
type TilePress struct {
	Text    string `json:"text"`
	Refused bool   `json:"refused,omitempty"`
}

// PressWaits is the sentence of a press sent at (the zero time: not known) and not
// answered by Core.
func PressWaits(press string, at time.Time) string {
	press += " sent, waiting for Core"
	if !at.IsZero() {
		press += " since " + clockTime(at)
	}
	return press
}

// PressRefused is the sentence of a press Core refused, with Core's reason.
func PressRefused(press, why string) string { return press + " refused: " + why }

// pressedAt is a press with when it was made; the zero time is not known, and
// nothing is said of it.
func pressedAt(press string, at time.Time) string {
	if at.IsZero() {
		return press
	}
	return press + " at " + clockTime(at)
}

// PressEnded is the sentence of a press of the station's log that was not done: the
// press, when it was made (pressedAt), the bin it was on ("" for none) and why, as
// Core's refusal or, not refused, as what became of it.
func PressEnded(press string, at time.Time, bin string, refused bool, why string) string {
	said := pressedAt(press, at)
	if bin != "" {
		said += " on bin " + bin
	}
	if refused {
		return PressRefused(said, why)
	}
	return said + ": " + why
}

// PressHeld is the sentence of a press that is remembered and goes by itself:
// when it was made (pressedAt) and what it waits on ("": not known).
func PressHeld(press string, at time.Time, waitsOn string) string {
	press = pressedAt(press, at) + " held"
	if waitsOn != "" {
		press += ": " + waitsOn
	}
	return press
}

// CoreWait is what a line's card says while an order of the line's waits for
// Core to take it (StationNodeView.CoreWait).
type CoreWait struct {
	// CanCancel: CANCEL calls the request off. False once a robot has moved for
	// it, and on a changeover's own orders; Why is then the reason, shown under
	// the button.
	CanCancel bool   `json:"can_cancel"`
	Why       string `json:"why,omitempty"`
}

func stationOrders(orders []Order, tileCore string, outbound string) []stationOrder {
	if orders == nil {
		return nil
	}
	now := time.Now().UTC()
	out := make([]stationOrder, len(orders))
	for i, o := range orders {
		out[i] = stationOrder{
			ID: o.ID, OrderType: o.OrderType, Status: o.Status, PayloadCode: o.PayloadCode,
			SourceNode: o.SourceNode, DeliveryNode: o.DeliveryNode, ETA: o.ETA, AutoConfirm: o.AutoConfirm,
			QueueReason: o.QueueReason, QueueCode: o.QueueCode, SiblingOrderID: o.SiblingOrderID, LaneHeld: o.LaneHeld,
			Departed: o.Departed, Elsewhere: o.Elsewhere, CreatedAt: o.CreatedAt, FaultLine: stationFaultLine(o, now),
			RobotID: o.RobotID, ReleaseSent: o.ReleaseSent, ReleaseUnsettled: o.ReleaseUnsettled, ReleaseWaits: o.ReleaseWaits, SentHome: o.SentHome,
			CancelSent: o.CancelSent, CancelRefused: o.CancelRefused, AwaitsCore: o.AwaitsCore(),
		}
		out[i].Destination, out[i].Source, out[i].DeliversHere, out[i].DeliversEmpty =
			legDestinations(o, tileCore, outbound)
	}
	return out
}

// legDestinations reads a leg's endpoints and its own steps into the four
// facts the board's order descriptions render: destination, source,
// deliversHere (the board's split) and deliversEmpty. The endpoint columns
// are Core's display word and are often blank on an Edge-authored leg — a
// swap's evac carries neither — so the leg's own steps are the honest read:
// its dropoffs name where it sets down, its first pickup where the cart came
// from. A group-resolved dropoff shows group with node in parens; the drop
// slot inside a market is Core's to choose, never this Edge's to guess.
func legDestinations(o Order, tileCore string, outbound string) (dest, src string, here, emptyIn bool) {
	dest, src = o.DeliveryNode, o.SourceNode
	here = o.DeliveryNode != "" && o.DeliveryNode == tileCore
	firstOut, last := "", ""
	prevPickupEmpty := false
	for _, s := range legSteps(o.StepsJSON) {
		if s.Action == "pickup" {
			prevPickupEmpty = s.Empty
			if src == "" && s.Node != "" {
				src = dropLabel(s.Node, "")
			}
			continue
		}
		if s.Action != "dropoff" || s.Node == "" {
			continue
		}
		last = dropLabel(s.Node, s.Group)
		if s.Node == tileCore {
			here, emptyIn = true, prevPickupEmpty
		} else if firstOut == "" {
			firstOut = dropLabel(s.Node, s.Group)
		}
	}
	if dest == "" {
		if here {
			dest = last
		} else if firstOut != "" {
			dest = firstOut
		} else {
			dest = outbound
		}
	}
	return dest, src, here, emptyIn
}

// legStep is one step of a leg's plan, the fields the destination and source
// read looks at. Declared locally rather than read as
// protocol.ComplexOrderStep so a Core-carried step shape — its resolved
// dropoffs name the group and the concrete node both — parses whole instead
// of losing the group to a struct without the field.
type legStep struct {
	Action string `json:"action"`
	Node   string `json:"node"`
	Group  string `json:"group"`
	Empty  bool   `json:"empty"`
}

// legSteps parses a leg's steps_json (the step list this Edge authors and
// Core carries back). A body that does not parse yields nil: an order with
// no readable steps is displayed from its endpoints alone, never guessed at.
func legSteps(stepsJSON string) []legStep {
	if stepsJSON == "" {
		return nil
	}
	var steps []legStep
	if err := json.Unmarshal([]byte(stepsJSON), &steps); err != nil {
		return nil
	}
	return steps
}

// dropLabel is one place a leg's step names, as the operator reads it: the
// node group with the concrete node in parens — "SYN_MARKET (SMN_003)" —
// when both are named and differ, either name alone otherwise.
func dropLabel(node, group string) string {
	if group != "" && node != "" && node != group {
		return group + " (" + node + ")"
	}
	if node != "" {
		return node
	}
	return group
}

// claimOutbound is a tile claim's outbound destination, the fallback a leg's
// destination line reads when neither the endpoints nor the steps name a
// place: the config's word for where this cell's produce goes. Nil-safe.
func claimOutbound(c *NodeClaim) string {
	if c == nil {
		return ""
	}
	return c.OutboundDestination
}

// stationFaultLine is the sentence a faulted order shows on the station, or "".
func stationFaultLine(o Order, now time.Time) string {
	if o.Status != protocol.StatusFaulted {
		return ""
	}
	var ref protocol.TermRef
	if o.FaultRef != nil {
		ref = *o.FaultRef
	}
	var since, deadline time.Time
	if o.FaultSince != nil {
		since = *o.FaultSince
	}
	if o.FaultDeadline != nil {
		deadline = *o.FaultDeadline
	}
	return protocol.BuildFaultLine(ref, since, deadline, now,
		time.Duration(o.FaultNoticeAfterS)*time.Second).Sentence()
}

// MarshalJSON is the station's JSON for a tile: a loader tile carries no
// active_claim (the board reads Loader), the bin carries the feed's Stocked
// rather than its count (stationBinState, from BinStocked), and an order
// carries the keys the glass reads (stationOrder). The Go tile keeps all three
// whole for the engine and the Production page's template, which reads them
// through Go fields and marshals only the bin, as a NodeBinState.
// PIN: TestStationNodeView_JSONShape.
func (v StationNodeView) MarshalJSON() ([]byte, error) {
	type plain StationNodeView
	p := plain(v)
	if p.Loader != nil {
		p.ActiveClaim = nil
	}
	var bin *stationBinState
	if b := p.BinState; b != nil {
		stocked := p.BinStocked != nil && *p.BinStocked
		bin = &stationBinState{
			BinID: b.BinID, Epoch: b.Epoch, BinLabel: b.BinLabel, BinTypeCode: b.BinTypeCode, Bare: b.Bare,
			PayloadCode: b.PayloadCode, Stocked: stocked, Partial: b.Partial, Manifest: b.Manifest,
			ManifestConfirmed: b.ManifestConfirmed, Occupied: b.Occupied,
			UOPCapacity: b.UOPCapacity, HeldSince: b.HeldSince, HeldFor: b.HeldFor,
			LockedAt: b.LockedAt,
		}
		if b.HeldSince != "" {
			bin.HeldUOP = b.UOPRemaining
		}
		if t := p.BinTotes; t != nil {
			bin.TotesOnCart, bin.TotesPerLayer = t.TotesOnCart, t.TotesPerLayer
		}
		bin.DisplayUOP = p.BinDisplayUOP
		p.BinState = nil
	}
	orders := stationOrders(p.Orders, p.Node.CoreNodeName, claimOutbound(p.ActiveClaim))
	p.Orders = nil
	return json.Marshal(struct {
		plain
		Orders   []stationOrder   `json:"orders"`
		BinState *stationBinState `json:"bin_state,omitempty"`
		Seen     *TileSeen        `json:"seen,omitempty"`
	}{p, orders, bin, v.Seen()})
}

// TileSeen is a loader's tile as a page draws it, which the page sends back with
// a request at the loader (engine requestSaw): the bin on it, 0 for none and nil
// where the station cannot say, and its orders, by their ids here.
type TileSeen struct {
	NodeID int64   `json:"node_id"`
	Node   string  `json:"node"`
	BinID  *int64  `json:"bin_id"`
	Orders []int64 `json:"orders"`
}

// Seen is the tile as TileSeen, nil for a tile of no loader. The station's JSON
// and the Production page's rows both carry it.
func (v StationNodeView) Seen() *TileSeen {
	if v.Loader == nil {
		return nil
	}
	seen := &TileSeen{NodeID: v.Node.ID, Node: v.Node.CoreNodeName, Orders: make([]int64, len(v.Orders))}
	for i, o := range v.Orders {
		seen.Orders[i] = o.ID
	}
	if b := v.BinState; b != nil {
		seen.BinID = new(int64)
		if b.Occupied {
			*seen.BinID = b.BinID
		}
	}
	return seen
}

// ReleasePurpose is one decision a node owes: "ready", "tooling_done" or
// "swap", and whether a leg is parked at a station wait of it. Offer is what
// the tile's changeover RELEASE of it offers, set only where the tile draws
// one (service.ReleaseOffers): a ready purpose other than swap, at a node its
// changeover task changes.
type ReleasePurpose struct {
	Purpose string         `json:"purpose"`
	Ready   bool           `json:"ready"`
	Offer   *release.Offer `json:"offer,omitempty"`
}

// StationAutoReorderSwitch is the switch on the board: On is the line's
// setting (Process.AutoReorderOff nil).
type StationAutoReorderSwitch struct {
	On bool `json:"on"`
}

// UOPRatio is the ratio a tile's count reads at: the bin's own part's
// (BinRatio) when it differs from the claim's, else the claim's
// (NodeClaim.PiecesPerCycle), else 1. The Production page's table reads it.
func (v StationNodeView) UOPRatio() int {
	if v.BinRatio > 0 {
		return v.BinRatio
	}
	if v.ActiveClaim != nil {
		return max(v.ActiveClaim.PiecesPerCycle, 1)
	}
	return 1
}

// Part is the part a tile names as standing here: the bin bound here's when it
// is a part the claim does not take (BinPart), else the claim's; "" with
// neither. The Production page's table reads it, the claim's part beside it as
// the part needed where BinPart is set, as the station's board does from the
// same fields (operator-board-model.js tilePart).
func (v StationNodeView) Part() string {
	if v.BinPart != "" {
		return v.BinPart
	}
	if v.ActiveClaim != nil {
		return v.ActiveClaim.PayloadCode
	}
	return ""
}
