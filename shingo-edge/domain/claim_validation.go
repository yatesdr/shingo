package domain

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"shingo/protocol"
	"shingo/shared/claimrules"
	"shingoedge/domain/flowspec"
)

// FieldError is one validation finding tagged with the request field it is
// about, so a client can render it ON that field instead of as one toast that
// says nothing about where to look.
//
// Field names are the WIRE names (snake_case, as on NodeClaimInput's json
// tags), not the editor's internal state names. The server is answering about
// the request body it was sent; mapping that to a DOM id is the client's job
// and the client is the only side that knows its own ids.
type FieldError struct {
	Field    string `json:"field"`
	Message  string `json:"message"`
	Severity string `json:"severity"`
}

// Severity values. A warning is advisory: the write proceeds and the client
// shows the note.
const (
	SeverityError   = "error"
	SeverityWarning = "warning"
)

// ClaimNodeContext is the DB-resolved context the membership check needs.
// ValidateNodeClaim stays pure by taking it as a value rather than reaching
// for a database.
//
// Checked says whether the caller was ABLE to look. False means the lookup
// failed or was not attempted — and absence of data must never render as a
// finding, so the membership warning is simply not emitted. A caller that
// cannot resolve the node must not produce "this node is not on your process".
type ClaimNodeContext struct {
	Checked bool
	// StyleProcessID is the process the claim's style belongs to.
	StyleProcessID int64
	// NodeProcessIDs are the processes that have a process_node row for the
	// claim's core_node_name. Plural on purpose: one physical slot is named by
	// several processes routinely — a shared loader window is the ordinary
	// case — which is exactly why this is a warning and not a refusal.
	NodeProcessIDs []int64
	// KnownCoreNodes is Core's synced node set, as a name set.
	//
	// NIL/EMPTY MEANS "COULD NOT LOOK", not "Core has no nodes". Core's list
	// arrives on the wire every couple of minutes and a fresh Edge, a restart
	// or a Kafka gap all leave it empty — refusing a configuration write on
	// that basis would brick setup exactly when someone is most likely to be
	// doing it. This is the same rule, and the same reasoning, as
	// coreNodeNameIsUnknown at the process-node write; the two should stay in
	// step.
	KnownCoreNodes map[string]bool
	// KnownScenePoints is the VENDOR MAP's point set — every location the
	// fleet knows, not just the ones Shingo gave a job to.
	//
	// This is the universe a key route is expressed in, and it is why the node
	// list is the wrong thing to validate one against: Shingo works in APs, so
	// KnownCoreNodes is a subset, and a plain waypoint — the feature's primary
	// use — is absent from it. Same nil-means-could-not-look rule as above.
	KnownScenePoints map[string]bool
	// Kinds is which of Core's nodes are lanes and which groups keep a level
	// of empties, for the leg refusals. Same could-not-look rule: empty sets
	// refuse nothing.
	Kinds CoreNodeKinds
}

// CoreNodeKinds is what a claim save reads off Core's node list beyond the
// names: which nodes are lanes, which groups keep a level of empties, which
// nodes are members of a node group, and which names the list holds at all.
//
// Lines name node groups, never lanes (owner, 2026-10-03). A leg that names a
// lane searches that lane only, so a bin put in a sibling lane of the same
// group is invisible to it. And a kanban holds empties: the store
// refuses a full there, so a consume line's fulls could be taken from it but
// never put back. Core refuses both for a loader at its own save; these sets
// let the Edge say the same at its claim and routing-set saves.
//
// WHERE CORE PICKS, A LINE NEVER NAMES A MEMBER (owner, 2026-11-11). A source
// or a destination names a node group or a node in no group: picking the
// member is Core's job, by the group's store and retrieve rules
// (protocol.MsgMemberIsCoresToPick). A source may be a member that is a loader
// home (owner, 2026-11-28; claimrules.SourceMayBeMember, the rule Core's
// plant-spec checker asks too). The members are the "Group.Child" names
// of Core's list, which the engine keeps as its group map. A slot inside a
// lane is never in the list, so in those roles a name a PLANT-WIDE list does
// not hold is refused too (Known, PlantWide); a station-scoped list leaves out
// names the station may still route to, so it refuses none on that account. A
// staging spot names the exact node.
//
// EMPTY REFUSES NOTHING. No node list heard yet leaves every set empty, and an
// older Core never sends the kanban flag, so its groups read as unmarked.
// Neither is evidence, and neither refuses a write.
type CoreNodeKinds struct {
	Lanes  map[string]bool
	Kanban map[string]bool
	// AcceptsPartials: windows of a loader that takes partly filled carriers,
	// and the groups above them (protocol.NodeInfo.AcceptsPartials). A partial
	// home may not be one.
	AcceptsPartials map[string]bool
	// MemberOf is each member of a node group, by its bare name, to the group.
	MemberOf map[string]string
	// Groups is every node group the list holds: an NGRP node and every group
	// of the group map. No staging is refused on one (NoStagingRefusal).
	Groups map[string]bool
	// Known is every name Core's list holds, as the engine keys it. Nil means
	// no list heard: a name absent from it refuses nothing then.
	Known map[string]bool
	// PlantWide is whether the list is Core's plant-wide one
	// (protocol.NodeListResponse.PlantWide). Only then is a name absent from
	// Known refused where Core picks.
	PlantWide bool
	// LoaderHomes is every position of Core's loaders, by its bare name: each
	// loader's windows, homes and buffers (protocol.LoaderInfo.Positions, the
	// node list's loaders, which the engine holds; WithLoaderHomes). A member
	// of a group that is one may be a source (LegRefusal). Nil when no loaders
	// were heard: then every member stays refused, as before.
	LoaderHomes map[string]bool
}

// WithLoaderHomes is k with the positions of Core's loaders as its loader
// homes, a set of its own: k and every reader's earlier copy are unchanged.
// No names leaves LoaderHomes nil.
func (k CoreNodeKinds) WithLoaderHomes(names []string) CoreNodeKinds {
	k.LoaderHomes = nil
	for _, n := range names {
		if n = strings.TrimSpace(n); n == "" {
			continue
		}
		if k.LoaderHomes == nil {
			k.LoaderHomes = map[string]bool{}
		}
		k.LoaderHomes[n] = true
	}
	return k
}

// IsLoaderHome reports whether name is a position of one of Core's loaders,
// looked up exact, then bare, as kindsHas does.
func (k CoreNodeKinds) IsLoaderHome(name string) bool { return kindsHas(k.LoaderHomes, name) }

// CoreNodeKindsOf reduces Core's node list, as the engine holds it, its group
// map (group → bare member names, Engine.CoreNodeGroups) and its scope to the
// sets. One pass over maps already in memory, at save time only.
func CoreNodeKindsOf(known map[string]protocol.NodeInfo, groups map[string][]string, plantWide bool) CoreNodeKinds {
	k := CoreNodeKinds{PlantWide: plantWide}
	set := func(m *map[string]bool, name string) {
		if *m == nil {
			*m = map[string]bool{}
		}
		(*m)[name] = true
	}
	for name, n := range known {
		set(&k.Known, name)
		if n.NodeType == protocol.NodeClassLANE {
			set(&k.Lanes, name)
		}
		if n.Kanban {
			set(&k.Kanban, name)
		}
		if n.AcceptsPartials {
			set(&k.AcceptsPartials, name)
		}
		if n.NodeType == protocol.NodeClassNGRP {
			set(&k.Groups, name)
		}
	}
	for group, members := range groups {
		set(&k.Groups, group)
		for _, m := range members {
			if k.MemberOf == nil {
				k.MemberOf = map[string]string{}
			}
			k.MemberOf[m] = group
		}
	}
	return k
}

// kindsHas looks a name up as the engine keys it: exact, then bare. The engine
// keys a group child by its bare name, and a leg may still carry the
// "Group.CHILD" form Core displays.
func kindsHas(set map[string]bool, name string) bool {
	if set[name] {
		return true
	}
	if i := strings.LastIndex(name, "."); i >= 0 {
		return set[name[i+1:]]
	}
	return false
}

// IsKanban reports whether name is a group Core keeps a level of empties in.
func (k CoreNodeKinds) IsKanban(name string) bool { return kindsHas(k.Kanban, name) }

// GroupOf is the node group name is a member of, "" when it is in none or the
// list does not say. Looked up exact, then bare, as kindsHas does.
func (k CoreNodeKinds) GroupOf(name string) string {
	if g := k.MemberOf[name]; g != "" {
		return g
	}
	if i := strings.LastIndex(name, "."); i >= 0 {
		return k.MemberOf[name[i+1:]]
	}
	return ""
}

// IsGroup reports whether name is a node group in Core's list.
func (k CoreNodeKinds) IsGroup(name string) bool { return kindsHas(k.Groups, name) }

// OneSpot reports whether name is one node a robot can wait at: named, and
// neither a lane nor a group by Core's list. An empty list says nothing
// against a name, so every named node is one spot then. A 2-Robot Swap's No
// staging may also wait at a group (NoStagingRefusal; rule 6,
// changeoverPlaces.newBinWaitsAt).
func (k CoreNodeKinds) OneSpot(name string) bool {
	name = strings.TrimSpace(name)
	return name != "" && !kindsHas(k.Lanes, name) && !k.IsGroup(name)
}

// Empty reports whether the kinds came from no node list: nothing is refused.
// A door that skips the leg rule when there is nothing to refuse asks this,
// never one set: a plant-wide list carries no lanes (a lane is a synthetic
// node's child), and its members and names are refused all the same.
func (k CoreNodeKinds) Empty() bool {
	return len(k.Lanes) == 0 && len(k.AcceptsPartials) == 0 && len(k.MemberOf) == 0 && len(k.Known) == 0 &&
		len(k.Groups) == 0
}

// LegRefusal is the refusal for a node named in a routing role, in the
// sentence Core and the claim editor both use, or "" when the name is fine.
//
// Every role refuses a lane, staging included (owner ruling, 2026-10-04): a
// staging node is a spot a robot waits at, and the keep-staged spare is read
// by that spot's name, while a lane has no bin of its own to answer with.
//
// A source and a destination are roles where Core picks: there a member of a
// node group is refused too, and so is a name Core's plant-wide list does not
// hold (a station-scoped list refuses no name for its absence). A source may be
// a member that is a loader home (claimrules.SourceMayBeMember). A staging
// spot names where a robot waits, the exact node, and a member is one.
func (k CoreNodeKinds) LegRefusal(role, name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return ""
	}
	if kindsHas(k.Lanes, name) {
		switch role {
		case RoutingRoleSource:
			return fmt.Sprintf("%s: %q", protocol.MsgLaneIsNotASource, name)
		case RoutingRoleStaging:
			return fmt.Sprintf("%s: %q", protocol.MsgLaneIsNotAStagingNode, name)
		default:
			return fmt.Sprintf("%s: %q", protocol.MsgLaneIsNotADestination, name)
		}
	}
	if role == RoutingRoleStaging {
		return ""
	}
	if g := k.GroupOf(name); g != "" &&
		(role != RoutingRoleSource || !claimrules.SourceMayBeMember(k.IsLoaderHome(name))) {
		return fmt.Sprintf("%s: %q is in %q", protocol.MsgMemberIsCoresToPick, name, g)
	}
	if k.PlantWide && len(k.Known) > 0 && !kindsHas(k.Known, name) {
		return fmt.Sprintf("%s: %q", protocol.MsgNotInCoresNodeList, name)
	}
	return ""
}

// ClaimLeg is one leg of a claim: the wire field, the routing role a node on
// it is offered in, and the node it names.
type ClaimLeg struct {
	Field, Role, Name string
}

// ClaimLegs lists the eight legs of a claim, in a fixed order. Every writer of
// a claim row asks about these eight through RefusedLegs, so a ninth leg added
// to the claim is added here or it is not checked anywhere. The keep-staged
// node is a leg: a robot sets a spare down there and lifts it from there, so
// it is offered as a staging node, and a lane is no more one than any other.
// So is the paired position's tool-change hold: a robot waits there with the
// new bin until Tooling done, which no robot can do in a lane.
func ClaimLegs(in NodeClaimInput) []ClaimLeg {
	return []ClaimLeg{
		{"inbound_source", RoutingRoleSource, in.InboundSource},
		{"outbound_destination", RoutingRoleDestination, in.OutboundDestination},
		{"containment_destination", RoutingRoleDestination, in.ContainmentDestination},
		{"partial_destination", RoutingRoleDestination, in.PartialDestination},
		{"inbound_staging", RoutingRoleStaging, in.InboundStaging},
		{"outbound_staging", RoutingRoleStaging, in.OutboundStaging},
		{"keep_staged_node", RoutingRoleStaging, OptValue(in.KeepStagedNode)},
		{"changeover_paired_staging", RoutingRoleStaging, OptValue(in.ChangeoverPairedStaging)},
	}
}

// RefusedLegs is every leg of the claim LegRefusal refuses (a lane, and where
// Core picks a member of a group or a name Core's list does not hold), each
// with its sentence, in ClaimLegs order. The claim editor shows one per field;
// the store refuses on the first (RefuseLegs). Empty kinds find nothing.
func (k CoreNodeKinds) RefusedLegs(in NodeClaimInput) []FieldError {
	if k.Empty() {
		return nil
	}
	var out []FieldError
	for _, leg := range ClaimLegs(in) {
		if msg := k.LegRefusal(leg.Role, leg.Name); msg != "" {
			out = append(out, FieldError{Field: leg.Field, Message: msg, Severity: SeverityError})
			continue
		}
		// A partial home keeps unfinished carriers there to finish them; a
		// loader whose windows take partials would unload them. Both cannot hold.
		if leg.Field == "partial_destination" && leg.Name != "" && k.AcceptsPartials[leg.Name] {
			out = append(out, FieldError{Field: leg.Field, Severity: SeverityError, Message: fmt.Sprintf(
				"%q is a loader whose windows take partial carriers to unload; a partial home keeps them to "+
					"finish, so name another node or group, or turn accept partials off on that loader", leg.Name)})
		}
	}
	return out
}

// ErrRefusedLeg matches every LegError, so a door can answer 400 rather than
// 500 without knowing which leg it was.
var ErrRefusedLeg = errors.New("a leg names a node it may not")

// LegError is a claim or routing write refused by LegRefusal.
// Field is the claim's wire field, or "" for a routing row, whose role is
// already in the sentence.
type LegError struct {
	Field, Message string
}

func (e *LegError) Error() string {
	if e.Field == "" {
		return e.Message
	}
	return e.Field + ": " + e.Message
}

// Is makes errors.Is(err, ErrRefusedLeg) true for every LegError.
func (e *LegError) Is(target error) bool { return target == ErrRefusedLeg }

// RefuseLegs is the store's form of RefusedLegs: the first refused leg as a
// *LegError, or nil.
func (k CoreNodeKinds) RefuseLegs(in NodeClaimInput) error {
	if legs := k.RefusedLegs(in); len(legs) > 0 {
		return &LegError{Field: legs[0].Field, Message: legs[0].Message}
	}
	return nil
}

// RefuseRoutingRow is the routing set's form: a row LegRefusal refuses in its
// role.
func (k CoreNodeKinds) RefuseRoutingRow(role, name string) error {
	if msg := k.LegRefusal(role, name); msg != "" {
		return &LegError{Message: msg}
	}
	return nil
}

// validateLegKinds refuses on the claim's legs what LegRefusal refuses
// (RefusedLegs, the same answer the store gives), a kanban as a consume
// claim's source, and a 2‑Robot Swap's No staging from a source that is not
// one spot (NoStagingRefusal, the store's noStaging). A field already refused
// for another reason is not refused twice.
func validateLegKinds(in NodeClaimInput, kinds CoreNodeKinds, reported map[string]bool, add func(field, msg string)) {
	for _, f := range kinds.RefusedLegs(in) {
		if !reported[f.Field] {
			add(f.Field, f.Message)
		}
	}
	if in.Role == protocol.ClaimRoleConsume && in.InboundSource != "" && !reported["inbound_source"] &&
		kinds.IsKanban(in.InboundSource) {
		add("inbound_source", fmt.Sprintf("%s: %q", protocol.MsgFullsFromAKanban, in.InboundSource))
	}
	// No staging waits at the source, so its kind is this rule's too
	// (NoStagingRefusal). After the tool change's rule, which reports the
	// field first on a marked row.
	marked := len(OptValue(in.ChangeoverEvacNodes)) > 0
	if msg := kinds.NoStagingRefusal(in, OptValue(in.KeepStagedNode), marked); msg != "" && !reported["inbound_staging"] {
		add("inbound_staging", msg)
	}
}

// ErrRunningPositionMove refuses the one mid-run edit the runtime cannot
// follow: the style the press is RUNNING stops naming a node a bin stands on,
// or starts naming one another part's bin stands on.
//
// IN domain BECAUSE THE STORE RAISES IT AND THREE LAYERS MATCH ON IT. Every
// runtime reader of the running flow resolves its claim by (active_style_id,
// core_node_name) and none of them caches — so a changed source, destination
// or key route is simply what the next trip uses, and that is the flexibility
// owner ruling R3 asked for. A POSITION is different: move the running style
// off PLN_01 and the bin physically standing there has no live claim, so the
// level sweep never refills it, the PLC tick stops counting the parts made off
// it, and every delivered/completed handler looks past it.
var ErrRunningPositionMove = errors.New("that position is running")

// ClaimContextSet is ONE process's claim context, resolved once and then
// answered per cell.
//
// THERE USED TO BE TWO BUILDERS. engine.flowClaimContext said in its own
// comment that it mirrored www's claimNodeContext, and the two had already
// drifted: the empty-plant-map log fired at one door and not the other, so
// whether an unverifiable key route left a trace depended on which screen the
// engineer had used. A single validator with two ways of being told what it
// is validating against is a validator that answers two questions.
//
// RESOLVED ONCE PER REQUEST, ANSWERED PER CELL. ForNode is a map lookup; the
// engine's version walked every process_node on the Edge for every cell of
// every save.
//
// Checked stays FALSE on any lookup failure, and that is the load-bearing
// part: "this node is not on your process" and "I could not find out" are
// different sentences, and only one of them belongs in front of an engineer.
type ClaimContextSet struct {
	checked        bool
	styleProcessID int64
	// nodeProcessIDs is core node name -> the processes with a process_node
	// row for it.
	nodeProcessIDs map[string][]int64
	knownCore      map[string]bool
	scenePoints    map[string]bool
	kinds          CoreNodeKinds
}

// ClaimContextInput is what NewClaimContextSet needs, as the caller already
// has it. Every field is optional in the could-not-look sense described on
// ClaimNodeContext: an empty Core node set or point set degrades the
// validator to a warning rather than refusing a write.
type ClaimContextInput struct {
	// StyleProcessID is the process whose flow is being validated.
	StyleProcessID int64
	// Nodes is every process_node on the Edge, as (core node name, process).
	Nodes []ClaimContextNode
	// KnownCoreNodes is Core's synced node set; KnownScenePoints is the
	// vendor map's point set.
	KnownCoreNodes   map[string]bool
	KnownScenePoints map[string]bool
	// Kinds is the lane and kanban sets (CoreNodeKindsOf).
	Kinds CoreNodeKinds
}

// ClaimContextNode is one process_node, reduced to the two fields the
// membership check reads. A struct rather than the store's row so domain
// keeps no dependency on the store.
type ClaimContextNode struct {
	CoreNodeName string
	ProcessID    int64
}

// NewClaimContextSet indexes one process's context. A zero StyleProcessID
// leaves the set unchecked, which is the same "could not look" answer both
// doors gave before.
func NewClaimContextSet(in ClaimContextInput) ClaimContextSet {
	if in.StyleProcessID == 0 {
		return ClaimContextSet{}
	}
	byName := make(map[string][]int64, len(in.Nodes))
	for _, n := range in.Nodes {
		byName[n.CoreNodeName] = append(byName[n.CoreNodeName], n.ProcessID)
	}
	return ClaimContextSet{
		checked:        true,
		styleProcessID: in.StyleProcessID,
		nodeProcessIDs: byName,
		knownCore:      in.KnownCoreNodes,
		scenePoints:    in.KnownScenePoints,
		kinds:          in.Kinds,
	}
}

// Kinds is the lane and kanban sets the set was built with, for the
// store writes that follow the validation.
func (s ClaimContextSet) Kinds() CoreNodeKinds { return s.kinds }

// ForNode is the per-cell context ValidateNodeClaim takes.
func (s ClaimContextSet) ForNode(coreNodeName string) ClaimNodeContext {
	if !s.checked || coreNodeName == "" {
		return ClaimNodeContext{}
	}
	return ClaimNodeContext{
		Checked:          true,
		StyleProcessID:   s.styleProcessID,
		NodeProcessIDs:   s.nodeProcessIDs[coreNodeName],
		KnownCoreNodes:   s.knownCore,
		KnownScenePoints: s.scenePoints,
		Kinds:            s.kinds,
	}
}

// validateKeyRoute is the Routing fieldset's half of ValidateNodeClaim, lifted
// out because it is a self-contained set of rules about one field pair and the
// parent had grown past the length the linter allows. It returns findings
// rather than appending, so the caller keeps the field order it controls.
//
// See NodeClaim.KeyRoute for the vendor semantics. The short version, because it
// is why these are ERRORS and not warnings: a point that does not exist or
// cannot be reached terminates the robot's waybill the moment the order is
// issued, so an unresolvable point stored quietly is an order that dies at
// dispatch with nothing on this side to explain it.
func validateKeyRoute(in NodeClaimInput, nodeCtx ClaimNodeContext) []FieldError {
	var out []FieldError
	add := func(field, msg string) {
		out = append(out, FieldError{Field: field, Message: msg, Severity: SeverityError})
	}
	route := OptValue(in.KeyRoute)
	// THE TABLE IS THE AUTHORITY, not a second copy of the mode check. This read
	// `in.IsLoaderNode()`, and KeyRoute is Forbidden for manual_swap and for
	// nothing else — so the two say the same thing today and the table is the
	// one that keeps saying it when a mode is added.
	if len(route) > 0 && flowspec.Steady(in.Role, in.SwapMode)[flowspec.KeyRoute] == flowspec.Forbidden {
		add("key_route", "Key route applies to robot-served claims; a manual_swap loader does not drive")
	}
	seenPoint := map[string]bool{}
	for i, pt := range route {
		if strings.TrimSpace(pt) == "" {
			add("key_route", fmt.Sprintf("Key route point %d is blank", i+1))
			continue
		}
		if seenPoint[pt] {
			// Not a vendor rule — a repeat is how a mis-click renders, and a
			// route that visits one point twice is never what was meant.
			add("key_route", fmt.Sprintf("Key route lists %q more than once", pt))
			continue
		}
		seenPoint[pt] = true
		// SELF_POSITION is the robot's own current location. The vendor
		// forbids it in keyRoute specifically, and it is the one value an
		// operator might reasonably type expecting "start where you are".
		if pt == "SELF_POSITION" {
			add("key_route", "SELF_POSITION is never valid in a key route")
			continue
		}
		// THE UNIVERSE IS THE MAP, NOT THE NODE LIST.
		//
		// A key route names points in the vendor's scene. Shingo works in APs,
		// so its node list is the subset it gave a job to, and a corridor
		// waypoint — the feature's primary use — is not in it. Validating
		// against the node list refused correct routes, confidently.
		//
		// EXACT MATCH. The node-list check used coreNodeResolves, which also
		// matches after the last dot so a bare child name resolves against
		// "Group.CHILD". That fallback belongs to node names; applied to map
		// points it makes "001" match "SMN.001", which is loose and narrow at
		// once. The scene stores instance names as SEER holds them and that is
		// what the fleet is handed.
		if len(nodeCtx.KnownScenePoints) > 0 {
			if !nodeCtx.KnownScenePoints[pt] {
				add("key_route", fmt.Sprintf(
					"Key route point %q is not on the plant map (%d points known). A point that does "+
						"not resolve terminates the robot's waybill the moment it is issued.",
					pt, len(nodeCtx.KnownScenePoints)))
			}
			continue
		}
		// NO MAP, NO REFUSAL — the CheckLocationTasks posture. An Edge that has
		// not heard from Core, or one whose Core predates the scene sync, knows
		// nothing about the map; saying so is honest and refusing on it would
		// make the field unusable exactly where it is most needed. The write
		// lands carrying a note that nobody checked it.
		out = append(out, FieldError{
			Field:    "key_route",
			Severity: SeverityWarning,
			Message: fmt.Sprintf(
				"Key route point %q could not be checked: the plant map has not been received from "+
					"Core. Saved unverified — a point that does not exist will terminate the robot's "+
					"waybill when the order is issued.", pt),
		})
	}
	// The vendor's literal values; anything else is silently ignored by SEER,
	// which is worse than being told.
	if task := OptValue(in.KeyTask); task != "" && task != "load" && task != "unload" {
		add("key_task", fmt.Sprintf("Key task must be \"load\", \"unload\", or empty; got %q", task))
	}

	return out
}

// ErrKeepStagedSpot marks a write refused by the dedicated-spot check
// (processes.CheckKeepStagedSpots): a configuration error, not a fault.
var ErrKeepStagedSpot = errors.New("keep_staged_node")

// KeptSpotMessage is the refusal both write paths give a claim whose
// keep-staged spot is not its inbound staging (claimrules.KeptSpotRefused).
var KeptSpotMessage = "Keep staged keeps its spare on this claim's inbound staging: set the keep-staged node to " +
	"the inbound staging, or turn keep staged off"

// KeepStagedModesMessage is the refusal both write paths give a claim that
// names a keep-staged node in a mode whose flowspec row forbids it.
var KeepStagedModesMessage = "A keep-staged node applies to swap claims only: " +
	SwapModeWord(protocol.SwapModeSequential) + ", " +
	SwapModeWord(protocol.SwapModeSingleRobot) + ", " +
	SwapModeWord(protocol.SwapModeTwoRobot) + " and " +
	SwapModeWord(protocol.SwapModeTwoRobotPressIndex)

// ValidateNodeClaim is the one server-side statement of what a claim must look
// like. Pure: no database, no HTTP, no logging.
//
// It consolidates checks that were previously split across three places — the
// browser's validateClaimState, the API handler, and UpsertClaim's own guards —
// with the browser as the ONLY holder of two of them (a required payload, and
// single_robot's staging pair). A check that lives only in the browser is not a
// check: the same write arrives from the HTTP API, an import and a stale tab.
//
// UpsertClaim keeps its own guards deliberately. This runs at API ingress and
// they run at the store, so a non-API caller still meets the store's.
// Duplication here is the point, not an oversight. The store's are not all of
// these: it takes a Sequential A/B claim with no source or no destination
// (StrictSteadyModes says why), which this refuses. The two doors'
// answers, case by case for every swap type, are held side by side in the
// shared save-rules golden (shared/saverules; store
// TestSaveRules_TheEdgesColumns), with Core's plant-spec checker's beside them.
//
// Returns findings in field order, errors and warnings mixed; the caller
// decides what to do with each severity via HasErrors.
func ValidateNodeClaim(in NodeClaimInput, nodeCtx ClaimNodeContext) []FieldError {
	var out []FieldError
	reported := map[string]bool{}
	add := func(field, msg string) {
		reported[field] = true
		out = append(out, FieldError{Field: field, Message: msg, Severity: SeverityError})
	}

	if in.StyleID == 0 {
		add("style_id", "style_id is required")
	}
	if in.CoreNodeName == "" {
		add("core_node_name", "core_node_name is required")
	}

	// swap_mode is required and must be one the editor can actually produce.
	// No default is safe: two_robot needs inbound staging and single_robot
	// needs both, so picking one would only trade a mode error for a more
	// misleading staging error.
	switch {
	case in.SwapMode == "":
		add("swap_mode", "swap_mode is required")
	case !slices.Contains(protocol.ConfigurableSwapModes(), in.SwapMode):
		add("swap_mode", fmt.Sprintf("%q is not a configurable swap mode", in.SwapMode))
	}

	// Board order. A negative position is not a position; absent means "no
	// opinion" and the store assigns the next free slot, which is why nil is
	// fine and -1 is not.
	if in.Sequence != nil && *in.Sequence < 0 {
		add("sequence", "Board order cannot be negative")
	}
	// The pack tolerance is a percent of the pack, 0 to MaxPackTolerancePct.
	// Refused past it rather than clamped: a typo would book half-empty bins
	// full. Not refused with strict pack off, where nothing reads it.
	if msg := PackToleranceRefusal(in.PackTolerancePct); msg != "" {
		add(string(flowspec.PackTolerancePct), msg)
	}
	// The hold limit is a number of parts. Not refused past the pack (one pack
	// is the most held) nor with strict pack off, where nothing reads it.
	if msg := HoldLimitRefusal(in.HoldLimit); msg != "" {
		add(string(flowspec.HoldLimit), msg)
	}
	for _, f := range []struct {
		field flowspec.Field
		n     int
	}{{flowspec.ReorderPoint, in.ReorderPoint}, {flowspec.LinesideSoftThreshold, in.LinesideSoftThreshold}} {
		if msg := NegativeCountRefusal(flowspec.Label(f.field), f.n); msg != "" {
			add(string(f.field), msg)
		}
	}

	// THE PER-MODE HALF READS ONE TABLE. Which fields this claim's mode
	// requires and which it must not carry is flowspec.Steady's answer, shared
	// with the store's guards, the changeover planner and the editor; this
	// function chooses the wording and nothing else. An unknown mode has
	// already been refused above and answers here as the retired "simple" row
	// does, so the findings beside that refusal keep their shape.
	spec := flowspec.Steady(in.Role, in.SwapMode)

	// manual_swap loaders carry no edge-side payload: Core owns the loader's
	// payload set from the loader board. Every other mode needs a primary.
	// The role guard is the historical one: a claim with no role at all is not
	// told to pick a payload (the store defaults its role to consume).
	//
	// The loader guard that used to sit here (`!in.IsLoaderNode()`) is the table
	// now: PayloadCode is Forbidden for manual_swap, so it is never Required for
	// a loader and the Required test already excludes one. Core owns a loader's
	// payload set, which is the reason behind both spellings.
	if (in.Role == protocol.ClaimRoleConsume || in.Role == protocol.ClaimRoleProduce) &&
		spec[flowspec.PayloadCode] == flowspec.Required && !ClaimInputHas(in, flowspec.PayloadCode) {
		add("payload_code", "Select a part")
	}

	validateSwapModeRouting(in, spec, add)
	if msg := StagingsCollide(in); msg != "" && !reported[string(flowspec.OutboundStaging)] {
		add(string(flowspec.OutboundStaging), msg)
	}
	if field, msg := SingleRobotStagingRefusal(in, OptValue(in.KeepStagedNode)); msg != "" && !reported[field] {
		add(field, msg)
	}

	// A MARKED NODE MUST BE ONE THIS CLAIM OCCUPIES.
	//
	// The marks name core nodes, so the only way to get them wrong is to name a
	// node this claim does not hold — a leftover from a re-pairing, or a typo.
	// Either way the clearance it asks for can never happen, because
	// MarkedEvacNodes correctly drops it, and the operator is never told.
	//
	// This is also what replaces the old indirection. When the marks named
	// positions ("front"/"paired"/"second") a re-pairing silently re-targeted
	// the clearance onto whatever node the claim now paired to. Refusing here
	// turns that same edit into a save-time message naming the node, which is
	// the direction every other gate in this file goes.
	marked := OptValue(in.ChangeoverEvacNodes)
	if len(marked) > 0 {
		if spec[flowspec.ChangeoverEvacNodes] == flowspec.Forbidden {
			add("changeover_evac_nodes",
				"A tool change applies to a line a robot serves; this claim's mode has no positions to clear")
		} else {
			held := in.ToolChangePositions()
			for _, node := range marked {
				if !slices.Contains(held, node) {
					add("changeover_evac_nodes", fmt.Sprintf(
						"%q is marked for changeover clearance but is not one of this claim's nodes", node))
				}
			}
			// A tool change holds the incoming carrier at inbound staging until
			// the operator's Tooling done, so a claim with marks names where.
			// START refuses the same changeover (refuseToolingChangeoverWithoutStaging)
			// for a row saved before this rule.
			if in.InboundStaging == "" {
				add("inbound_staging",
					"A tool change holds the new carrier at inbound staging. Set inbound staging on this claim.")
			}
		}
	}

	// CARRY-OVER: refuse a disposition the cell cannot carry out, at SAVE time
	// and by name.
	//
	// "outbound_staging" walks the kept bin to the cell's outbound staging spot
	// and back. With no such spot configured there is nowhere to walk it, and
	// the alternatives are both bad: silently falling back to clearing means an
	// operator who asked for a short hop gets a supermarket round-trip and is
	// never told, and refusing at CHANGEOVER time means finding out with a
	// press down and people waiting. The arm gate's doctrine is that a
	// configuration which cannot work is refused where it is written.
	if disp := OptValue(in.ChangeoverCarryoverDisposition); disp != "" {
		if !disp.Valid() {
			add("changeover_carryover_disposition", fmt.Sprintf("%q is not a carry-over disposition", disp))
		} else if disp == CarryoverOutboundStaging && in.OutboundStaging == "" {
			add("changeover_carryover_disposition",
				"Keeping a carried-over part at outbound staging requires an outbound staging node on this claim")
		}
		if disp != CarryoverReplace && len(marked) == 0 {
			add("changeover_carryover_disposition",
				"A carry-over disposition only applies to positions marked for changeover clearance; this claim marks none")
		}
	}

	// Which robot brings the next carrier is press-index choreography; nothing
	// else has two robots to swap between.
	if in.RefillBy != nil && !in.RefillBy.OrDefault().Valid() {
		add("refill_by", fmt.Sprintf("%q is not a robot that brings the next carrier", *in.RefillBy))
	} else if ClaimInputHas(in, flowspec.RefillBy) && spec[flowspec.RefillBy] == flowspec.Forbidden {
		add("refill_by",
			"Robot 2 or Robot 3 bringing the next carrier applies to "+swapModeLabel(protocol.SwapModeTwoRobotPressIndex)+" only")
	}

	// A kept spare is what a swap fetches its carrier from, and only the four
	// swap modes fetch one. The store refuses the same claim (modeArmViolation)
	// by the same table.
	if ClaimInputHas(in, flowspec.KeepStagedNode) && spec[flowspec.KeepStagedNode] == flowspec.Forbidden {
		add("keep_staged_node", KeepStagedModesMessage)
	} else if keep := OptValue(in.KeepStagedNode); claimrules.KeptSpotRefused(keep, in.InboundStaging) {
		// Keep staged is a switch on the inbound staging (claimrules
		// KeptSpotRefused, the rule Core's checker and the store ask too).
		add("keep_staged_node", KeptSpotMessage)
	}

	// STRICT MODES REFUSE EVERY FIELD THEY DO NOT USE (D4). The four rules
	// above are the ones the server always had; for a strict mode the rest of
	// the row's Forbidden entries are refused too, so a populated value the
	// editor would have cleared is refused when it arrives any other way. The
	// store reads the same answer through the same function, which is what
	// makes the two write paths agree. A field a rule above already reported
	// is not reported twice.
	for _, v := range SteadyViolations(in) {
		if v.Need != flowspec.Forbidden || reported[string(v.Field)] {
			continue
		}
		add(string(v.Field), fmt.Sprintf("%s does not use %s; clear it", swapModeLabel(in.SwapMode), flowspec.Label(v.Field)))
	}

	validateLegKinds(in, nodeCtx.Kinds, reported, add)

	out = append(out, validateKeyRoute(in, nodeCtx)...)

	// Positions must be distinct, whatever the mode names them. Any two the
	// same is a step whose pickup and dropoff are one node — a robot asked to
	// move a bin to where it already is.
	//
	// The front/back pair is checked here: the browser never compared the back
	// against the front, and neither did the store.
	//
	// SEQUENTIAL IS THE SECOND MODE THAT PAIRS, and the paragraph above already
	// said "whatever the mode names them" while the guard named one mode. An A/B
	// pair whose two positions are the same node is a press with one position
	// pretending to be two: resolveSequentialActivePull hands back that name for
	// both sides, and the parked order and the active order then evacuate and
	// refill the SAME slot — two robots, one bin, and a cutover gated on an
	// order that is clearing the position it is waiting for.
	if in.SwapMode == protocol.SwapModeTwoRobotPressIndex || in.SwapMode == protocol.SwapModeSequential {
		if in.PairedCoreNode != "" && in.PairedCoreNode == in.CoreNodeName {
			add("paired_core_node", "Paired core node must differ from this claim's own (Core Node)")
		}
	}

	// ── no partner on Sequential A/B: a WARNING, never a refusal ────────
	//
	// Blank is a one-node line since final brief 2b: its two orders work its
	// own node, which stands empty from Order A's lift until Order B sets the
	// next bin down. A partner forgotten on a real A/B line reads exactly the
	// same, and nothing on the claim tells the two apart (the owner chose a
	// blank partner over a switch column), so the save says in one line what
	// the blank means and saves. The composer shows it through the preview
	// (engine's flowWarnings); TestValidateNodeClaim_SequentialWithNoPartnerSaves.
	out = append(out, noPartnerWarning(in)...)
	if !HasErrors(out) {
		out = append(out, noStagingWarning(in)...)
	}

	// ── membership: a WARNING, never a refusal ──────────────────────────
	//
	// A claim pointing at a node that is not on its style's process is very
	// often a mis-pick, and it produces orders that dispatch to a slot nobody
	// on this line owns. But it is NOT always wrong: one physical slot is
	// legitimately named by several processes — a shared loader window is the
	// ordinary case — so refusing would block a working configuration to catch
	// a likely typo. Say it and let the engineer decide.
	if nodeCtx.Checked && in.CoreNodeName != "" && in.StyleID != 0 {
		if len(nodeCtx.NodeProcessIDs) > 0 && !slices.Contains(nodeCtx.NodeProcessIDs, nodeCtx.StyleProcessID) {
			out = append(out, FieldError{
				Field: "core_node_name",
				Message: fmt.Sprintf("%q is not a node on this style's process — it belongs to %s. "+
					"That is legitimate for a shared slot such as a loader window, and a mis-pick otherwise.",
					in.CoreNodeName, describeProcessIDs(nodeCtx.NodeProcessIDs)),
				Severity: SeverityWarning,
			})
		}
	}

	return out
}

// noPartnerWarning is ValidateNodeClaim's one line on a Sequential A/B claim
// with no partner, a one-node line: a warning, never a refusal (final brief
// 2b, point 3). None for any other claim.
func noPartnerWarning(in NodeClaimInput) []FieldError {
	if in.SwapMode != protocol.SwapModeSequential || in.PairedCoreNode != "" || in.CoreNodeName == "" {
		return nil
	}
	return []FieldError{{
		Field:    "paired_core_node",
		Message:  in.CoreNodeName + " has no partner: one node, empty from each lift until the next bin is set down",
		Severity: SeverityWarning,
	}}
}

// SavedPair is the claim's paired position as the save stores it: as sent on a
// mode whose flowspec row names the paired position (two_robot_press_index, its
// back position; sequential, its partner), and blank on every other mode. The store's write (processes.UpsertClaim) and its
// model (MaterializeClaim) both take it from here.
//
// WHY THE SAVE DROPS IT RATHER THAN LEAVING IT. The Edge's chain asks the
// mode (NodeClaim.DependentPositions: a press-index claim's positions, none for
// any other mode), while Core's FedClaimSQL, the SEND BACK line and every
// mode-blind reader of the column (Positions, the cell picture, the bins watch
// list, isInactivePairedNode) ask only whether a paired position is filled in.
// A paired name left on a two_robot claim read as a press fed from behind at
// Core and as nothing on the Edge's chain. Dropped here, the stored shape and
// the mode agree by construction, so FedClaimSQL is DependentPositions
// (store.TestFedShapeIsTheDependentPositions_ThroughTheSave). The editor already
// cleared the field on a mode change (flowspec Forbidden); this is the
// same answer for every other writer. A strict mode refuses the value before
// this is asked (SteadyViolations), as D4 rules; rows stored before the rule
// were cleared once by an Edge upgrade, since retired with the migration chain
// onto the v59 baseline ("refactor(edge): retire the migration chain at v59
// onto a baseline").
func (in NodeClaimInput) SavedPair() string {
	if flowspec.Steady(in.Role, in.SwapMode)[flowspec.PairedCoreNode] == flowspec.Forbidden {
		return ""
	}
	return in.PairedCoreNode
}

// SavedStaging is the inbound staging a claim is stored with. On a 2‑Robot Swap
// with no keep-staged spot a staging equal to the source is No staging, and
// No staging is stored blank (brief J J1): the screens wrote the source there
// until then, and a preset, an import or an old screen may still, so one
// choice keeps one stored form. spot is the keep-staged node and marked
// whether the row marks positions for a tool change, both as they will be
// stored. A marked row keeps its staging: a tool change holds the new cart
// there and needs it named (ValidateNodeClaim), whatever node it is. Every
// other claim keeps its staging as given.
func (in NodeClaimInput) SavedStaging(spot string, marked bool) string {
	if in.SwapMode == protocol.SwapModeTwoRobot && spot == "" && !marked && in.InboundStaging != "" &&
		strings.TrimSpace(in.InboundStaging) == strings.TrimSpace(in.InboundSource) {
		return ""
	}
	return in.InboundStaging
}

// NoStagingRefusal is the save's one rule for a 2‑Robot Swap with No staging
// (its staging as stored, SavedStaging, blank): the supply waits under the new
// cart at the source (rule 6, engine changeoverPlaces.newBinWaitsAt), so the source must be a place
// a robot can wait: one spot, or a group, where Core sends the wait to the
// member its pickup resolves (owner, 2026-11-28, brief M answer 1a); a lane
// is refused. A keep-staged spot leaves it nowhere to wait (the carrier is
// fetched from the spot). The sentence names the source, or "" when the claim
// is fine. A lane is told only when Core's node list says so; an empty list
// refuses nothing on that account, as LegRefusal.
func (k CoreNodeKinds) NoStagingRefusal(in NodeClaimInput, spot string, marked bool) string {
	if in.SwapMode != protocol.SwapModeTwoRobot || in.SavedStaging(spot, marked) != "" {
		return ""
	}
	src := strings.TrimSpace(in.InboundSource)
	word := swapModeLabel(protocol.SwapModeTwoRobot)
	const waits = "with No staging the robot waits under the new cart at the source"
	switch {
	case src == "":
		return word + " requires a staging spot or a source: " + waits + ", and this line names none"
	case spot != "":
		return fmt.Sprintf("%s requires a staging spot here: this line fetches its cart from its keep-staged spot %s, "+
			"so it cannot wait at the source", word, spot)
	case kindsHas(k.Lanes, src):
		return fmt.Sprintf("%s requires a staging spot here: %s, which must be one spot or a group, and %s is a lane",
			word, waits, src)
	}
	return ""
}

// SingleRobotStagingRefusal is the save's rule for a 1‑Robot Swap's two
// stagings (owner, 2026-11-28, brief M answer 2), the type that parks the old
// bin (flowspec.Facts.ParksOldBin): both set, or neither. With
// neither (No staging) one robot takes the old bin out to the outbound
// destination, then fetches the new one from the inbound source and sets it
// down (the direct trip, rule 8), so the source is required, and a kept spot is
// refused (keep-staged needs a staging node, answer 1b). One staging set and
// one blank is refused on the blank one. It returns the field and the
// sentence, or "" when the claim is fine. spot is the keep-staged node as it
// will be stored. The outbound destination is the row's own Required field.
func SingleRobotStagingRefusal(in NodeClaimInput, spot string) (field, msg string) {
	if f, _ := flowspec.FactsOf(in.SwapMode); !f.ParksOldBin {
		return "", ""
	}
	stgIn, stgOut := strings.TrimSpace(in.InboundStaging), strings.TrimSpace(in.OutboundStaging)
	word := swapModeLabel(in.SwapMode)
	switch {
	case stgIn == "" && stgOut != "":
		return string(flowspec.InboundStaging), word + " requires inbound staging, or neither staging (No staging)"
	case stgOut == "" && stgIn != "":
		return string(flowspec.OutboundStaging), word + " requires outbound staging, or neither staging (No staging)"
	case stgIn != "":
		return "", ""
	case strings.TrimSpace(spot) != "":
		return string(flowspec.InboundStaging), fmt.Sprintf("%s requires a staging spot here: this line fetches "+
			"its cart from its keep-staged spot %s, and a kept spot needs a staging node", word, spot)
	case strings.TrimSpace(in.InboundSource) == "":
		return string(flowspec.InboundSource), word + " requires an inbound source with No staging: one robot " +
			"takes the old bin out, then fetches the new one from it"
	}
	return "", ""
}

// noStagingWarning is ValidateNodeClaim's one line on a 1‑Robot Swap with No
// staging: a warning, never a refusal (owner, 2026-11-28, brief M answer 2),
// in the words the changeover preview gives rule 8's direct trip. None for any
// other claim.
func noStagingWarning(in NodeClaimInput) []FieldError {
	if f, _ := flowspec.FactsOf(in.SwapMode); !f.ParksOldBin || strings.TrimSpace(in.InboundStaging) != "" ||
		strings.TrimSpace(in.OutboundStaging) != "" || in.CoreNodeName == "" {
		return nil
	}
	return []FieldError{{
		Field: string(flowspec.InboundStaging),
		Message: in.CoreNodeName + " has no staging: one robot takes the old bin out first, then brings the new " +
			"one, so the line stands bare longer",
		Severity: SeverityWarning,
	}}
}

// HasErrors reports whether any finding is a refusal rather than advice.
func HasErrors(findings []FieldError) bool {
	for _, f := range findings {
		if f.Severity == SeverityError {
			return true
		}
	}
	return false
}

func describeProcessIDs(ids []int64) string {
	switch len(ids) {
	case 0:
		return "no process"
	case 1:
		return fmt.Sprintf("process %d", ids[0])
	default:
		return fmt.Sprintf("processes %v", ids)
	}
}

// routingRequiredMessages is what each routing refusal says the mode requires,
// per mode; validateSwapModeRouting puts swapModeLabel in front of it, so the
// mode is named by the one word table and never spelled here.
//
// WHICH fields a mode requires is flowspec.Steady's answer, not this map's:
// the map only says how to phrase it, in the words the editor has always
// shown. An entry with no wording still refuses — validateSwapModeRouting
// falls back to the field's label — so a table change cannot be silenced by
// forgetting a sentence here; TestRoutingRequiredMessagesAreTotal says when
// one is missing.
//
// The sequential arm is the reason this map exists at all. Every other mode's
// routing was refused here, at save time, by the person who can fix it, and
// sequential fell straight through the switch: a claim with no partner, no
// destination or no source saved clean and failed much later at START, the
// node naming a builder instead of a field. The fields worded here are the
// ones the per-node builder cannot do without, the ones it names when it
// refuses (engine needsDirectTripFields): the destination and the source. The
// partner left the list with final brief 2b: a
// sequential position with no partner is a one-node line, which the builder
// plans as its own active side, so the save and the plan take it together.
var routingRequiredMessages = map[protocol.SwapMode]map[flowspec.Field]string{
	protocol.SwapModeSingleRobot: {
		// Its two stagings are Used: both or neither, SingleRobotStagingRefusal
		// (brief M answer 2).
		flowspec.OutboundDestination: "an outbound destination",
	},
	protocol.SwapModeTwoRobot: {
		// Robot B takes the old cart straight there. Its staging is Used: No
		// staging waits at the source, and NoStagingRefusal is its rule.
		flowspec.OutboundDestination: "an outbound destination",
	},
	protocol.SwapModeManualSwap: {
		// Without it the post-swap bin has nowhere to go and the node
		// deadlocks.
		flowspec.OutboundDestination: "an outbound destination",
	},
	protocol.SwapModeTwoRobotPressIndex: {
		flowspec.PairedCoreNode:      "a paired core node",
		flowspec.OutboundDestination: "an outbound destination",
	},
	protocol.SwapModeSequential: {
		flowspec.OutboundDestination: "an outbound destination",
		flowspec.InboundSource:       "an inbound source",
	},
}

// StagingsCollide is the refusal of a swap that parks the old bin (a 1-Robot
// Swap, flowspec.Facts.ParksOldBin) whose inbound and outbound staging are one
// node, or "" when the claim is fine. The one robot sets the new
// bin down on its inbound staging, lifts the old bin off the line and parks it on
// its outbound staging: with one node for both, the park is a set-down on a node
// the new bin is standing on. Core's plant-spec check has refused it since it
// was written (shingo-core plantspec Validate, the single_robot arm), in these
// words; the Edge's save took it until brief M, M6.3 (2026-11-28). The API
// (ValidateNodeClaim) and the store's guard (store/processes modeArmViolation)
// both ask it. Pins: TestValidateNodeClaim_Invariants and the store's
// TestUpsertClaim_EnforcesFlowspec.
func StagingsCollide(in NodeClaimInput) string {
	if f, _ := flowspec.FactsOf(in.SwapMode); !f.ParksOldBin {
		return ""
	}
	stg := strings.TrimSpace(in.InboundStaging)
	if stg == "" || stg != strings.TrimSpace(in.OutboundStaging) {
		return ""
	}
	return fmt.Sprintf("%s inbound staging and outbound staging must be distinct nodes (got %q for both — new + old bins collide)",
		swapModeLabel(in.SwapMode), stg)
}

// swapModeLabel is the mode's name as the editor's messages say it: the
// screens' word (SwapModeWord), so a refusal names the mode the operator
// picked in the same spelling the chip shows. A loader/unloader claim has no
// chip word, and an unknown mode falls back to its wire value.
func swapModeLabel(mode protocol.SwapMode) string {
	if w := SwapModeWord(mode); w != "" {
		return w
	}
	if mode == protocol.SwapModeManualSwap {
		return "A loader/unloader claim"
	}
	return string(mode)
}

// validateSwapModeRouting refuses a claim whose ROUTING does not match the
// choreography its swap mode will run. It consults flowspec.Steady for the
// mode's Required routing fields — the same table the planner reads at plan
// time — and reports them in flowspec.RoutingFields order, which is the order
// the per-mode switch this replaced used to report them in.
//
// Split out of ValidateNodeClaim for length, and it is the right seam anyway:
// everything left there is invariant over every claim (a style, a node, a legal
// mode, a non-negative board order), while this is the per-mode half. It takes
// the caller's `add` so findings keep their original order.
func validateSwapModeRouting(in NodeClaimInput, spec map[flowspec.Field]flowspec.Need, add func(field, msg string)) {
	for _, f := range flowspec.RoutingFields() {
		if spec[f] != flowspec.Required || ClaimInputHas(in, f) {
			continue
		}
		what, ok := routingRequiredMessages[in.SwapMode][f]
		if !ok {
			what = flowspec.Label(f)
		}
		add(string(f), swapModeLabel(in.SwapMode)+" requires "+what)
	}
}
