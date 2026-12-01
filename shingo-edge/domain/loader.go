package domain

import (
	"fmt"
	"slices"
	"strings"

	"shingo/protocol"
)

// loader.go — the Edge runtime's first-class bin-loader aggregate (B1, the
// foundation of the multi-window refactor; see
// bin-loader-multiwindow-reviews-2026-06-12/FINAL-ADJUDICATION.md, checkpoint C0).
//
// A value type with constructor-enforced invariants and typed identifiers. It
// began as an additive shape with no runtime consumer; that is long past. The
// resolver returns *Loader through a LoaderStore, and the older (node, claim)
// shim it replaced is gone. The loader's budget is not the Edge's: Core counts
// and places every carrier a loader is asked for (dispatch.ReplenishLoader).
//
// Why it exists: "what loader is this node part of" is answered once, by a
// typed aggregate that owns its windows and its payload set, rather than
// re-derived per caller from a core_node_name and scattered boolean predicates.
// The station board and the asks read it.

// ── Typed domain identifiers ────────────────────────────────────────
//
// Newtypes over string so the compiler rejects the A1 bug class — an empty count
// keyed by the wrong node string (process_node vs core_node; see
// [[shingo_manual_swap_core_node_scoping]]). Adopted on NEW surfaces only (this
// type and the delivery-set query). Legacy string call sites
// convert at the boundary; this is deliberately NOT a repo-wide rename.

type (
	// LoaderID is the stable identity of a bin-loader aggregate: Core's
	// loader_key token ("loader:<id>"), never a node name. Callers treat it
	// opaquely. Distinct from NodeID so a physical node can never be passed
	// where a loader identity is expected.
	LoaderID string

	// NodeID is a physical node's core_node_name — a shared loader's window or
	// a dedicated loader's position. The order delivery_node lives in this
	// space.
	NodeID string

	// PayloadCode identifies a payload (part) type. The empty value means
	// "unassigned"; whether a member is a window or a position is the loader's
	// LoaderLayout, never an empty payload.
	PayloadCode string
)

func (id LoaderID) String() string   { return string(id) }
func (n NodeID) String() string      { return string(n) }
func (p PayloadCode) String() string { return string(p) }

// ── Enums ───────────────────────────────────────────────────────────

// LoaderLayout is the structural shape of a loader. It is the single authoritative
// layout discriminator in code — never inferred from "does it have positions" or
// "is the payload empty" (the live bug this replaced in loaderMemberNodes). Values
// mirror the Core aggregate's loaders.Layout* constants and the wire.
type LoaderLayout string

const (
	LayoutSharedWindow       LoaderLayout = protocol.LoaderLayoutSharedWindow
	LayoutDedicatedPositions LoaderLayout = protocol.LoaderLayoutDedicatedPositions
)

// LoaderRole is produce (a bin loader: operator fills empties) or consume (an
// unloader: operator empties fulls). Mirrors protocol.ClaimRole's loader values.
type LoaderRole string

const (
	RoleProduce LoaderRole = LoaderRole(protocol.ClaimRoleProduce)
	RoleConsume LoaderRole = LoaderRole(protocol.ClaimRoleConsume)
)

func (r LoaderRole) valid() bool { return r == RoleProduce || r == RoleConsume }

// LoaderReplenishment is operator (the operator stages/clears at the board) or
// threshold (UOP threshold replenishment — Core's threshold monitor fires the empties).
// A consume loader (unloader) is always operator: its single mode is the
// window-queue drain. Mirrors the Core aggregate's loaders.Replenishment* constants.
type LoaderReplenishment string

const (
	ReplenishmentOperator  LoaderReplenishment = protocol.LoaderReplenishmentOperator
	ReplenishmentThreshold LoaderReplenishment = protocol.LoaderReplenishmentThreshold
)

// ── Member types ────────────────────────────────────────────────────

// Window is one load point of a shared_window loader. Every window presents the
// same shared demand; an empty may be delivered to ANY free window, and all
// windows draw on the loader's single budget. One physical bin per window.
type Window struct {
	Node NodeID
}

// Position is one dedicated home of a dedicated_positions loader: one node bound
// to one payload with its own replenishment policy. Positions do NOT share a
// budget — each is an independent one-bin slot for a distinct payload.
type Position struct {
	Node    NodeID
	Payload PayloadCode // "" when the operator hasn't assigned a payload yet
	// HomeKind is Core's own classification of this position: HomeKindHome or
	// HomeKindBuffer. Core sends one on every position.
	//
	// It exists because Payload == "" answers two questions at once: a BUFFER
	// slot pins no payload, and so does a HOME the operator has dragged in but
	// not yet assigned. Core keeps them apart (bin_loader_homes.home_kind, read
	// by InSourcePool to leave an unassigned home out of the source pool); the
	// Edge could not, and classified an unpinned home as a buffer.
	HomeKind string
}

// Position home kinds, mirroring Core's bin_loader_homes.home_kind.
const (
	HomeKindHome   = protocol.LoaderHomeKindHome
	HomeKindBuffer = protocol.LoaderHomeKindBuffer
)

// IsBuffer reports whether this position is a kept-partial BUFFER slot: Core's
// answer, never inferred from an empty payload (an unassigned home pins no
// payload either). Pinned by TestPositionIsBuffer.
func (p Position) IsBuffer() bool {
	return p.HomeKind == HomeKindBuffer
}

// ── The aggregate ───────────────────────────────────────────────────

// Loader is the Edge runtime's first-class bin-loader aggregate. Fields are
// unexported and every instance is built through a constructor, so an invalid
// loader is unconstructible rather than validated downstream:
//
//   - a shared layout with per-position payloads is unrepresentable — the
//     shared constructor takes a payload SET, not positions, so the type
//     signature alone forbids it (stronger than a runtime check);
//   - zero windows / zero positions, zero payloads on a shared loader that
//     does not act as an unloader, empty node ids, and empty payloads in the
//     shared set are rejected by the constructors (a consume or stage-2 shared
//     loader may declare zero payloads — see NewSharedWindowLoader);
//   - the slot count is DERIVED, never passed, so a slot count below the member count
//     cannot be expressed.
//
// The resolver and the station board hang off this type. Immutable
// after construction (no setters); slice accessors return copies so callers
// cannot mutate the aggregate's state.
type Loader struct {
	id            LoaderID
	name          string // Core's loader name - the stage-2 banner's group match
	role          LoaderRole
	layout        LoaderLayout
	replenishment LoaderReplenishment
	windows       []Window      // shared_window only
	positions     []Position    // dedicated_positions only
	payloadSet    []PayloadCode // shared_window only — the shared allowed set
	slotCount     int           // total physical slots: a shared loader's empty-in budget (N windows, never 2N); a dedicated loader's position count

	// Optional runtime config carried so the empty-in / completion paths need
	// neither the legacy claim nor a second lookup. Set via LoaderOption.
	inboundSource      string // the empty market L1s source from
	outboundDest       string // the market filled (L2) / emptied (U2) bins go to on completion
	funnelWindows      bool   // shared_window only: take one window at a time instead of spreading (see FunnelWindows)
	leavesBare         bool   // stage 1 of a two-stage unloader: its CLEAR leaves the cart bare (see LeavesBare)
	takesBare          bool   // stage 2 of a two-stage unloader: its windows take stage 1's bare carts (see TakesBare)
	autoPush           bool   // a freed window re-pulls this unloader's next full (see WithAutoPush)
	pulledDirectly     bool   // finished carts stay for the process to pull off its windows (see PulledDirectly)
	holdLoaded         bool   // loaded carts hold until the operator pushes them or the dwell expires (see HoldLoaded)
	dwellMinutes       int    // HoldLoaded's safety net: the minutes a cart stays held with no push (see DwellMinutes)
	boardHidesIdle     bool   // the board leaves off spots with nothing to do (see BoardHidesIdle)
	boardShowsAllParts bool   // the board lists every part, not only the running style's (see BoardShowsAllParts)
	noClearPartials    bool   // dedicated only: the board offers no home clear (see NoClearPartials)
}

// LoaderOption sets optional runtime config on a constructed Loader. Variadic, so
// existing call sites that don't carry this config compile unchanged.
type LoaderOption func(*Loader)

// WithInboundSource sets the empty market a loader's L1 retrieve_empty orders
// source from (claim.InboundSource / CoreLoader.InboundSource).
func WithInboundSource(src string) LoaderOption {
	return func(l *Loader) { l.inboundSource = src }
}

// WithOutboundDest sets the market a loader's FILLED bin (L2) / an unloader's
// EMPTIED bin (U2) is sent to on completion (claim.OutboundDestination /
// CoreLoader.OutboundDest). The completion handlers read it off the aggregate.
func WithOutboundDest(dst string) LoaderOption {
	return func(l *Loader) { l.outboundDest = dst }
}

// WithFunnelWindows restricts a shared_window loader to ONE window at a time:
// empties funnel to its first window on a budget of 1 rather than spreading one
// bin per window (CoreLoader.FunnelWindows, owned by Core's bin_loaders row).
// Core decides from its own row; nothing on the Edge reads this copy since
// every carrier a loader asks for is Core's to place.
//
// Not passing the option leaves it false, which is SPREAD — the behaviour every
// loader has. The whole field is stated as the restriction for exactly that
// reason: a loader built without knowing about this setting behaves the way
// loaders behaved before the setting existed.
func WithFunnelWindows(funnel bool) LoaderOption {
	return func(l *Loader) { l.funnelWindows = funnel }
}

// NewSharedWindowLoader builds a shared_window loader: N windows presenting one
// shared payload set, drawing on one budget (= the window count). Returns an
// error rather than a half-built aggregate on any invariant violation.
func NewSharedWindowLoader(id LoaderID, role LoaderRole, repl LoaderReplenishment, windows []Window, payloadSet []PayloadCode, opts ...LoaderOption) (*Loader, error) {
	if id == "" {
		return nil, fmt.Errorf("loader: empty id")
	}
	if !role.valid() {
		return nil, fmt.Errorf("loader %s: invalid role %q", id, role)
	}
	if len(windows) == 0 {
		return nil, fmt.Errorf("loader %s: shared_window needs at least one window", id)
	}
	for i, w := range windows {
		if w.Node == "" {
			return nil, fmt.Errorf("loader %s: window %d has empty node", id, i)
		}
	}
	for i, p := range payloadSet {
		if p == "" {
			return nil, fmt.Errorf("loader %s: empty payload at index %d in shared set", id, i)
		}
	}
	l := &Loader{
		id:            id,
		role:          role,
		layout:        LayoutSharedWindow,
		replenishment: repl,
		windows:       append([]Window(nil), windows...),
		payloadSet:    append([]PayloadCode(nil), payloadSet...),
		slotCount:     len(windows),
	}
	for _, o := range opts {
		o(l)
	}
	// A loader stages empties FOR a payload, so it needs at least one. A loader
	// that acts as an unloader may declare none: the stage-2 window of a
	// two-stage unloader (TakesBare, a produce loader since 2026-10-29) is fed
	// directly by stage 1 and offered no fulls, and a consume one may be too.
	// With no payloads, ServesPayload is false for every code (no
	// LoaderForPayload match, no U1) and the unloader sweep offers nothing and
	// reads nothing (TestSharedWindowZeroPayloads_ByRole,
	// TestUnloaderSweep_ZeroPayloadSharedWindow_ZeroReads).
	if len(l.payloadSet) == 0 && !l.ActsAsUnloader() {
		return nil, fmt.Errorf("loader %s: shared_window needs at least one payload", id)
	}
	return l, nil
}

// NewDedicatedPositionsLoader builds a dedicated_positions (home-location) loader:
// N independent one-bin positions, each its own node and payload. A position with
// an empty payload is legal (the operator has not assigned one yet) — what is
// rejected is an empty node id or zero positions.
func NewDedicatedPositionsLoader(id LoaderID, role LoaderRole, repl LoaderReplenishment, positions []Position, opts ...LoaderOption) (*Loader, error) {
	if id == "" {
		return nil, fmt.Errorf("loader: empty id")
	}
	if !role.valid() {
		return nil, fmt.Errorf("loader %s: invalid role %q", id, role)
	}
	if len(positions) == 0 {
		return nil, fmt.Errorf("loader %s: dedicated_positions needs at least one position", id)
	}
	for i, p := range positions {
		if p.Node == "" {
			return nil, fmt.Errorf("loader %s: position %d has empty node", id, i)
		}
	}
	l := &Loader{
		id:            id,
		role:          role,
		layout:        LayoutDedicatedPositions,
		replenishment: repl,
		positions:     append([]Position(nil), positions...),
		slotCount:     len(positions),
	}
	for _, o := range opts {
		o(l)
	}
	return l, nil
}

// ── Accessors (the fields are unexported; these are read-only) ───────

func (l *Loader) ID() LoaderID                       { return l.id }
func (l *Loader) Name() string                       { return l.name }
func (l *Loader) Role() LoaderRole                   { return l.role }
func (l *Loader) Layout() LoaderLayout               { return l.layout }
func (l *Loader) Replenishment() LoaderReplenishment { return l.replenishment }

// InboundSource is the empty market this loader's L1 retrieve_empty orders source
// from (empty when not configured — Core then falls back to a global FIFO scan).
func (l *Loader) InboundSource() string { return l.inboundSource }

// OutboundDest is the market this loader's filled bin (L2) / unloader's emptied bin
// (U2) is sent to on completion. Empty when not configured — the completion handler
// then logs and skips rather than firing a malformed move.
func (l *Loader) OutboundDest() string { return l.outboundDest }

// UsesOperatorStaging reports whether this loader is supplied by operator-driven
// opportunistic staging — the window-free push — rather than by the automatic
// threshold path. A consume loader is always operator, so this is true for it.
//
// THE SWITCH MEANS WHAT IT SAYS. This used to be true ALSO for a threshold
// loader with no threshold configured: such a loader would be signalled by
// nobody, so it quietly fell back to operator staging instead. The intent was
// to keep it from starving, and the effect was worse — the loader ran in a mode
// no screen reported. Every surface said "threshold" while the carriers arriving
// at it came from the operator push, and the only trace was one warning line at
// startup.
//
// So: threshold on means Core's threshold path runs, for whatever thresholds
// Core has configured. Configure none and nothing fires, which Core's loader and
// inventory pages say ("no threshold set"); the threshold is Core's, and the
// Edge holds no copy of it. Threshold off means the push. Two modes, each doing
// what it is called.
func (l *Loader) UsesOperatorStaging() bool {
	return l.replenishment == ReplenishmentOperator
}

func (l *Loader) IsShared() bool    { return l.layout == LayoutSharedWindow }
func (l *Loader) IsDedicated() bool { return l.layout == LayoutDedicatedPositions }

// FunnelWindows reports whether this loader takes its empties ONE window at a
// time (budget 1, all to the first window) rather than spreading one bin per
// window. Core owns the setting; see WithFunnelWindows for why it reads as the
// restriction. Meaningless for a dedicated loader, whose positions never shared
// a budget.
func (l *Loader) FunnelWindows() bool { return l.funnelWindows }

// WithLeavesBare marks this unloader as the stage-1 half of a two-stage
// unloader (CoreLoader.LeavesBare; Core owns it — a loader with a second
// stage). Not passing the option is an ordinary unloader.
func WithLeavesBare(on bool) LoaderOption {
	return func(l *Loader) { l.leavesBare = on }
}

// LeavesBare reports whether this unloader's CLEAR leaves the cart with no bin
// on it (stage 1 of a two-stage unloader). The Edge does nothing with the cart's
// type there: it posts a blank code and Core stamps the cart's own bare marker,
// derived from the cart's type, so several cart types can run through one
// stage 1. The board reads it to show the one-tap "Full off" panel.
func (l *Loader) LeavesBare() bool { return l.leavesBare }

// WithTakesBare marks this loader as the stage-2 half of a two-stage unloader
// (CoreLoader.TakesBare; Core owns it — the loader some stage 1 names as its
// second stage). Not passing the option is any other loader.
func WithTakesBare(on bool) LoaderOption {
	return func(l *Loader) { l.takesBare = on }
}

// TakesBare reports whether this loader's windows take the bare carts stage 1
// leaves (LeavesBare's mirror): a person there puts a bin back on the cart.
// Stage 2 is a produce loader (Core, 2026-10-29); it acts as an unloader all
// the same (ActsAsUnloader), and nothing asks a carrier into its windows:
// stage 1 or Core's stage-2 pull brings every cart.
func (l *Loader) TakesBare() bool { return l.takesBare }

// ActsAsUnloader reports whether this loader's windows are worked as an
// unloader's: role consume, or a stage 2 (TakesBare) whatever its role. The
// board's cards, the CLEAR's send-out and PUSH EMPTY key on it; the paths
// that bring a full in stay on role consume, and the paths that ask an empty
// in refuse a stage 2.
func (l *Loader) ActsAsUnloader() bool { return ActsAsUnloader(l.role, l.takesBare) }

// ActsAsUnloader is the one rule behind Loader.ActsAsUnloader,
// NodeClaim.ActsAsUnloader and TileLoader.ActsAsUnloader: an unloader, or a
// stage 2 whatever its role.
func ActsAsUnloader(role LoaderRole, takesBare bool) bool {
	return role == RoleConsume || takesBare
}

// WithAutoPush sets whether a CLEAR, a PUSH EMPTY or this unloader's own
// empty-out landing re-pulls its next full (CoreLoader.AutoPush, owned by
// Core's bin_loaders.auto_push). Not passing it leaves false, which is what
// every Core-owned unloader did while the flag lived only on the stored claim.
func WithAutoPush(on bool) LoaderOption {
	return func(l *Loader) { l.autoPush = on }
}

// WithName carries Core's loader name - the stage-2 banner's group match
// (CoreLoader.Name, owned by Core's bin_loaders.name).
func WithName(name string) LoaderOption {
	return func(l *Loader) { l.name = name }
}

// WithPulledDirectly marks a loader, any but a stage 1, whose finished carts the
// process pulls straight off its windows (CoreLoader.PulledDirectly, owned by
// Core's bin_loaders.pulled_directly).
func WithPulledDirectly(on bool) LoaderOption {
	return func(l *Loader) { l.pulledDirectly = on }
}

// PulledDirectly reports whether this loader's finished carts stay on its
// windows for the process to pull: its CLEAR sends the cart nowhere, and the
// board says the cart waits for the line.
func (l *Loader) PulledDirectly() bool { return l.pulledDirectly }

// WithHoldLoaded marks a stage-2 loader whose loaded carts hold until the
// operator pushes them or the dwell expires (CoreLoader.HoldLoaded, owned by
// Core's bin_loaders.hold_loaded).
func WithHoldLoaded(on bool) LoaderOption {
	return func(l *Loader) { l.holdLoaded = on }
}

// HoldLoaded reports whether this loader's loaded carts hold for the push.
func (l *Loader) HoldLoaded() bool { return l.holdLoaded }

// WithDwellMinutes carries the hold's safety net, in minutes (CoreLoader.
// DwellMinutes, owned by Core's bin_loaders.dwell_minutes). Zero means the
// default 5.
func WithDwellMinutes(min int) LoaderOption {
	return func(l *Loader) {
		l.dwellMinutes = min
		if l.dwellMinutes <= 0 {
			l.dwellMinutes = 5
		}
	}
}

// DwellMinutes reports the hold's safety net, in minutes.
func (l *Loader) DwellMinutes() int { return l.dwellMinutes }

// WithBoardSettings carries how the station's board draws (CoreLoader's
// BoardHidesIdle and BoardShowsAllParts, owned by Core's bin_loaders). Display
// only: nothing on the engine side reads either.
func WithBoardSettings(hidesIdle, showsAllParts bool) LoaderOption {
	return func(l *Loader) { l.boardHidesIdle, l.boardShowsAllParts = hidesIdle, showsAllParts }
}

// BoardHidesIdle reports whether the board leaves off a card or home with
// nothing to do.
func (l *Loader) BoardHidesIdle() bool { return l.boardHidesIdle }

// BoardShowsAllParts reports whether the board lists every part the station
// takes, rather than only what a running style needs.
func (l *Loader) BoardShowsAllParts() bool { return l.boardShowsAllParts }

// WithNoClearPartials turns off a dedicated loader's Clear partials
// (CoreLoader.NoClearPartials, owned by Core's bin_loaders.no_clear_partials).
// Not passing the option leaves it false, the clear every loader has.
func WithNoClearPartials(off bool) LoaderOption {
	return func(l *Loader) { l.noClearPartials = off }
}

// NoClearPartials reports whether this loader's Clear partials is off: no
// home of it names a buffer partial to bring home (StationService.StampBins),
// and its board draws no buffer section. Core refuses the clear too.
func (l *Loader) NoClearPartials() bool { return l.noClearPartials }

// Positions returns a copy of the dedicated positions (nil for shared_window).
func (l *Loader) Positions() []Position { return append([]Position(nil), l.positions...) }

// PayloadSet returns a copy of the shared allowed payload set (nil for dedicated;
// a dedicated loader's payloads live per-position).
func (l *Loader) PayloadSet() []PayloadCode { return append([]PayloadCode(nil), l.payloadSet...) }

// loadablePayloadCodes returns the flattened set of payload codes an operator may
// load or request at this loader: the shared allowed set (shared_window) plus any
// dedicated-position payloads. This is the Core-owned source of truth that the
// load/request gates and the operator board both read, so they never disagree
// about what is loadable. SynthClaim seeds its AllowedPayloadCodes from the same set.
func (l *Loader) loadablePayloadCodes() []string {
	codes := make([]string, 0, len(l.payloadSet)+len(l.positions))
	for _, p := range l.payloadSet {
		codes = append(codes, string(p))
	}
	for _, pos := range l.positions {
		if pos.Payload != "" {
			codes = append(codes, string(pos.Payload))
		}
	}
	return codes
}

// PayloadAt returns the payload pinned to the dedicated position at coreNode.
// Only meaningful for a dedicated_positions loader: each position is one node
// bound to one payload. A shared_window window, an unpinned home, or a buffer
// slot carries no payload — ("", false). A node that isn't a position of this
// loader also returns ("", false).
func (l *Loader) PayloadAt(coreNode NodeID) (PayloadCode, bool) {
	for _, pos := range l.positions {
		if pos.Node == coreNode {
			return pos.Payload, pos.Payload != ""
		}
	}
	return "", false
}

// LoadablePayloadCodesAt scopes loadablePayloadCodes to a SPECIFIC member node.
// For a dedicated_positions loader each position is a one-payload home, so the
// loadable set AT that node is just its own pinned payload (an unpinned home or a
// buffer slot has none → nil). For a shared_window loader every window offers the
// whole shared set, so it returns loadablePayloadCodes() unchanged. This is the
// per-node truth the operator board and the load/request gate must read for a
// dedicated loader: a home must advertise (and the gate accept) only its own part,
// never the other positions' parts. SynthClaim seeds AllowedPayloadCodes from it.
func (l *Loader) LoadablePayloadCodesAt(coreNode NodeID) []string {
	if l.IsDedicated() {
		if p, ok := l.PayloadAt(coreNode); ok {
			return []string{string(p)}
		}
		return nil
	}
	return l.loadablePayloadCodes()
}

// StageTwoPart is a part a line takes from a stage 2, and that line's role. A
// pair serves either side the same way: stage 1 takes off what comes back from
// the line, stage 2 puts on what the line needs, an empty for a produce line
// (Role produce) and a full for a consume line (Role consume).
type StageTwoPart struct {
	Part string
	Role protocol.ClaimRole
}

// Stage 2's sides (StageTwoSide): which of EMPTY ON and FULL ON its bare-cart
// card offers beside PARTIAL ON.
const (
	StageTwoSideProduce = "produce"
	StageTwoSideConsume = "consume"
	StageTwoSideMixed   = "mixed"
)

// StageTwoParts is what the lines take from this stage 2: the parts of the
// claims given (the Edge's live claims), produce or consume, whose inbound
// source names one of this loader's windows, or a group holding one. groups is
// Core's group membership as the node list carried it (group name to member
// names). In the claims' order, each part and role once; nil at a loader that
// does not take bare carts. A loader claim is no line and is skipped.
//
// No wire field and no Core read: both callers hold the claims and the groups
// already (the station view's served pass, and the LOAD's gate). Pinned by
// TestStageTwoParts_TheLinesThatSourceFromStageTwo.
func (l *Loader) StageTwoParts(claims []NodeClaim, groups map[string][]string) []StageTwoPart {
	if !l.takesBare {
		return nil
	}
	places := map[string]bool{}
	for _, n := range l.DeliveryNodes() {
		places[string(n)] = true
	}
	for g, members := range groups {
		for _, m := range members {
			if places[m] {
				places[g] = true
				break
			}
		}
	}
	var out []StageTwoPart
	seen := map[StageTwoPart]bool{}
	for i := range claims {
		c := &claims[i]
		if c.IsLoaderNode() || !places[strings.TrimSpace(c.InboundSource)] {
			continue
		}
		role := protocol.ClaimRoleConsume
		if c.Role == protocol.ClaimRoleProduce {
			role = protocol.ClaimRoleProduce
		}
		for _, p := range c.AllowedPayloads() {
			if sp := (StageTwoPart{Part: p, Role: role}); p != "" && !seen[sp] {
				seen[sp] = true
				out = append(out, sp)
			}
		}
	}
	return out
}

// StageTwoSide is which lines a stage 2 serves, from its StageTwoParts: all
// produce, all consume, mixed, or "" when no line sources from it.
func StageTwoSide(parts []StageTwoPart) string {
	var produce, consume bool
	for _, p := range parts {
		if p.Role == protocol.ClaimRoleProduce {
			produce = true
		} else {
			consume = true
		}
	}
	switch {
	case produce && consume:
		return StageTwoSideMixed
	case consume:
		return StageTwoSideConsume
	case produce:
		return StageTwoSideProduce
	}
	return ""
}

// StageTwoPartCodes is the parts of parts, each once, in order; of only role
// when role is set. All of them are what PARTIAL ON offers and the LOAD's gate
// accepts at a stage 2; the consume ones are what FULL ON offers.
func StageTwoPartCodes(parts []StageTwoPart, role protocol.ClaimRole) []string {
	var out []string
	for _, p := range parts {
		if (role == "" || p.Role == role) && !slices.Contains(out, p.Part) {
			out = append(out, p.Part)
		}
	}
	return out
}

// SynthClaim builds an in-memory, NON-PERSISTED manual_swap NodeClaim that
// represents this loader at coreNode. It is the Core-owned-loader path's stand-in
// for a per-style style_node_claim: a node that is a window/position of a Core
// loader but has no edge claim still must read as a manual_swap loader node for
// the operator board + load/clear runtime to engage. ID stays 0 to mark it
// synthetic — it is never written back, and callers MUST guard `ID == 0` before
// using the id as a foreign key (e.g. runtime active_claim_id). AllowedPayloadCodes
// is scoped to THIS node (LoadablePayloadCodesAt): a dedicated home carries only
// its own pinned payload, a shared window the whole set — so loadablePayloads
// resolves the same per-node truth off the claim that the gate does.
//
// TWO SYNTHESIZED CLAIMS EXIST IN THIS PACKAGE AND THEIR ID RULES ARE OPPOSITE.
//
//	Loader.SynthClaim (here)        ID == 0.       There is no persisted row
//	                                               anywhere. Guard ID == 0 before
//	                                               using it as a foreign key.
//	SynthesizePositionClaim    ID == parent's. A press position's claim IS a
//	                                               view of the parent press-index
//	                                               row, and node tasks store that
//	                                               id so FromClaimID/ToClaimID
//	                                               resolve back to it.
//
// Neither is ever written back. The difference is whether the thing being
// stood in for exists: a Core-owned loader window has no claim at all, while a
// press position has one — its parent's. Reading a position's ID as "synthetic, so
// zero" would break the position resolver; writing a loader's ID anywhere would
// dangle. See PositionClaimFromParent in process.go for the position side.
func (l *Loader) SynthClaim(coreNode NodeID) *NodeClaim {
	return &NodeClaim{
		CoreNodeName:        string(coreNode),
		Role:                protocol.ClaimRole(l.role),
		SwapMode:            protocol.SwapModeManualSwap,
		AllowedPayloadCodes: l.LoadablePayloadCodesAt(coreNode),
		InboundSource:       l.inboundSource,
		OutboundDestination: l.outboundDest,
		AutoConfirm:         true, // mandatory for bin_loader claims (auto-confirm delivery)
		AutoPush:            l.autoPush,
		PulledDirectly:      l.pulledDirectly,
		TakesBare:           l.takesBare,
	}
}

// Contains reports whether node is one of this loader's member nodes (a window or a
// position) — used to resolve a loader from any of the physical nodes that belong to
// it. The loader IDENTITY (l.id) is NOT compared: after the step-4 cutover it is the
// loader_key token, not a node name, so a loader is never a node.
// Every loader has >=1 materialised member, so the identity is never needed here.
func (l *Loader) Contains(node NodeID) bool {
	for _, w := range l.windows {
		if w.Node == node {
			return true
		}
	}
	for _, p := range l.positions {
		if p.Node == node {
			return true
		}
	}
	return false
}

// ServesPayload reports whether this loader can stage the payload: any member of
// the shared set for shared_window, or any position's payload for dedicated.
func (l *Loader) ServesPayload(p PayloadCode) bool {
	if l.IsShared() {
		return slices.Contains(l.payloadSet, p)
	}
	for _, pos := range l.positions {
		if pos.Payload == p {
			return true
		}
	}
	return false
}

// IsBoardWindow is THE rule for which of a loader's members a board works as
// a tile, and so which a screen should hold: every window of a shared_window
// loader, and every home of a dedicated one; never a dedicated loader's buffer
// spot, which the board draws from the loader itself (the buffer strip), so
// one on a screen as well is a second tile with no part. Two readers, one
// rule: Loader.BoardWindows (the page's "Core added") and
// store.CoreLoader.BoardWindows ("Make a screen" and the loader gaps).
// Pinned by TestIsBoardWindow and TestBoardWindows_TheCacheAndTheAggregateAgree.
func IsBoardWindow(layout LoaderLayout, homeKind string) bool {
	return layout != LayoutDedicatedPositions || !(Position{HomeKind: homeKind}).IsBuffer()
}

// BoardWindows is the members a board works as tiles (IsBoardWindow), in
// Core's order. Pinned by TestLoader_BoardWindows.
func (l *Loader) BoardWindows() []NodeID {
	var out []NodeID
	for _, w := range l.windows {
		if IsBoardWindow(l.layout, "") {
			out = append(out, w.Node)
		}
	}
	for _, p := range l.positions {
		if IsBoardWindow(l.layout, p.HomeKind) {
			out = append(out, p.Node)
		}
	}
	return out
}

// DeliveryNodes is the set of nodes a carrier for this loader may be delivered
// to — every window for shared_window, every position for dedicated. Core
// chooses among them (loaders.DeliveryTargets); the Edge reads the set for
// its own windows (the unloader's ownWindow and the order-table check,
// unloaderPullsCovered).
func (l *Loader) DeliveryNodes() []NodeID {
	if l.IsShared() {
		out := make([]NodeID, len(l.windows))
		for i, w := range l.windows {
			out[i] = w.Node
		}
		return out
	}
	out := make([]NodeID, len(l.positions))
	for i, p := range l.positions {
		out[i] = p.Node
	}
	return out
}
