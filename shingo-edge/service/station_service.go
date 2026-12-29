package service

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	_ "sync" // the plain lock inlines only where sync is imported (protocol/lockcheck)
	"sync/atomic"
	"time"

	"shingo/protocol"
	"shingo/protocol/clock"
	"shingo/protocol/lockcheck"
	"shingoedge/domain"
	"shingoedge/internal/lockorder"
	"shingoedge/store"
	"shingoedge/store/catalog"
	"shingoedge/store/lineside"
	"shingoedge/store/orders"
	"shingoedge/store/processes"
	"shingoedge/store/stations"
)

// claimsByCoreNode indexes a style's node claims by core node name — the
// batched form of GetStyleNodeClaimByNode for a whole board. Exact rather than
// approximate: style_node_claims declares UNIQUE(style_id, core_node_name), so
// there is at most one claim per (style, node) and the map cannot lose one.
func claimsByCoreNode(db *sql.DB, styleID int64) (map[string]processes.NodeClaim, error) {
	claims, err := processes.ListClaims(db, styleID)
	if err != nil {
		return nil, err
	}
	out := make(map[string]processes.NodeClaim, len(claims))
	for _, c := range claims {
		out[c.CoreNodeName] = c
	}
	return out, nil
}

// pressPositionClaimsForBoard derives the per-position claim for every press
// position a fanned-out changeover gave its own task, keyed by process node
// ID; nil when the board has no changeover tasks, so an ordinary poll pays
// nothing. Such a position has no style_node_claims row (the planner
// synthesizes its claim in memory, and UpsertClaim refuses the press_position
// marker), so the claim is derived as the planner derives it: the task's
// FromClaimID or ToClaimID names the parent press-index row, and
// domain.PositionClaimFromParent synthesizes it. A position that fails a check
// is left claimless: a wrong claim is worse than none.
// PIN: TestBuildView_FannedOutPositionGetsSynthesizedClaim
func pressPositionClaimsForBoard(
	db *sql.DB,
	nodes []processes.Node,
	nodeTasks map[int64]processes.NodeTask,
	activeClaims, targetClaims map[string]processes.NodeClaim,
) map[int64]*processes.NodeClaim {
	if len(nodeTasks) == 0 {
		return nil
	}
	out := map[int64]*processes.NodeClaim{}
	// Parent claims are shared by the positions of one press, so read each at most
	// once. A failed read caches nil and is not retried per position.
	parents := map[int64]*processes.NodeClaim{}
	for _, node := range nodes {
		if node.CoreNodeName == "" {
			continue
		}
		if _, ok := activeClaims[node.CoreNodeName]; ok {
			continue
		}
		if _, ok := targetClaims[node.CoreNodeName]; ok {
			continue
		}
		task, ok := nodeTasks[node.ID]
		if !ok {
			continue
		}
		position := pressPositionClaim(task, node.CoreNodeName, func(id int64) *processes.NodeClaim {
			parent, loaded := parents[id]
			if !loaded {
				parent, _ = processes.GetClaim(db, id)
				parents[id] = parent
			}
			return parent
		})
		if position != nil {
			out[node.ID] = position
		}
	}
	return out
}

// pressPositionClaim is a fanned-out press position's claim, derived from its
// changeover task's parent press-index claim (parentOf reads it, nil when it
// cannot), or nil. Drop and Swap carry the position's material on
// FromClaimID, Add only ToClaimID; From names what sits there, which an evac
// release acts on. domain.PositionClaimFromParent is the derivation the
// changeover's actions use too, so the view never draws buttons that refuse;
// nil (not a position this press-index parent names) stays claimless.
func pressPositionClaim(task processes.NodeTask, coreNode string, parentOf func(int64) *processes.NodeClaim) *processes.NodeClaim {
	claimID := task.FromClaimID
	if claimID == nil {
		claimID = task.ToClaimID
	}
	if claimID == nil {
		return nil
	}
	parent := parentOf(*claimID)
	if parent == nil {
		return nil
	}
	return domain.PositionClaimFromParent(parent, coreNode)
}

// LoaderResolver resolves the Core-owned loader a node belongs to, for the
// operator view. It is declared here because service sits below the engine;
// the engine injects its own resolver (SetLoaderResolver), so the view and
// the runtime answer "which loader is this node part of" the same way. A
// clean miss is (nil, nil) and BuildView takes the node's stored claim; an
// error does the same rather than invent a loader.
type LoaderResolver interface {
	// LoaderForNode resolves the loader (any role) a node belongs to, so the view
	// can treat a Core-owned loader's window or position as a loader tile even
	// when it has no per-style edge claim. (nil, nil) on a clean miss.
	LoaderForNode(coreNode domain.NodeID) (*domain.Loader, error)
}

// StationService owns operator-station CRUD and the two orchestrations that
// span stations, processes, orders and lineside: SetNodes (sync a station's
// process_nodes) and BuildView (the operator HMI projection).
type StationService struct {
	// edgeStationUID is this Edge's own identity: the bins feed's loader-window
	// watch is scoped to the loaders Core assigned to it (SetEdgeStationUID).
	edgeStationUID string
	db             *store.DB
	// loaders resolves a node's parent loader for the operator view
	// (SetLoaderResolver). Optional: nil makes no tile a loader tile.
	loaders LoaderResolver
	// keepStaged resolves a line's keep-staged keeper word; nil leaves
	// KeepStagedNote empty. The engine injects KeepStagedNote.
	keepStaged func(coreNodeName string) domain.KeepStagedWord
	// unloaderAsk resolves an unloader window's pending U1 note (the engine's
	// UnloaderAskNote); nil leaves AskPending empty.
	unloaderAsk func(coreNodeName string) string
	// coreWait reads a line's orders for one sent and not yet taken by Core
	// (the engine's coreWaitAt); nil leaves CoreWait unset. Optional.
	coreWait func(claim *processes.NodeClaim, nodeID int64, rows []domain.Order, task *processes.NodeTask) *domain.CoreWait
	// worksLine answers whether a live order works its line or another of the
	// claim's positions (the engine's worksTheCell); nil marks none Elsewhere.
	worksLine func(o *domain.Order, claim *processes.NodeClaim) bool
	// oldOrdersAt answers which orders a changeover is still clearing (the
	// engine's OldOrdersAt); nil reads none.
	oldOrdersAt func(co *processes.Changeover, live []orders.Order) (map[int64]string, error)
	// partCarriers resolves a part to the carriers Core's catalog lists for it
	// (the carrier rule's list, nil for none) and whether the catalog has
	// arrived, for a served row's carriers and rides. Optional: unset leaves
	// both empty, which the board reads as unknown rather than guessing.
	partCarriers func(part string) ([]string, bool)
	// binsRow is the bins copy's row for a Core node, for the part of the cart
	// at a seat that records none (cartPart).
	binsRow func(coreNode string) (protocol.NodeBinsRow, bool)
	// pressed is a seat as the presses that wait there leave it, from memory: what
	// its tile counts and what its RELEASE offers. Optional: unset reads the seat.
	pressed func(*processes.RuntimeState) *processes.RuntimeState
	// carrierCatalog is Core's payload-to-bin-type catalog, for an unloader
	// tile's carriers. Optional: unset leaves carriers empty.
	carrierCatalog func() []protocol.PayloadBinTypeInfo
	// binTypeFamilies is Core's carrier family per bin type, for a board that offers
	// carriers and the new-part form's carrier list. Optional: unset sends none,
	// its panels do not filter, and the new-part door is not drawn.
	binTypeFamilies func() map[string]string
	// coreAnswers reports whether Core's last heartbeat ack named an ask kind
	// (the engine's CoreAnswers). Optional: unset is a Core that answers none,
	// and the new-part door is not drawn.
	coreAnswers func(kind string) bool
	// coreNodes reports the Core node names this edge currently knows, as a
	// set. Optional: unwired or empty accepts every name (unknownCoreNodes).
	coreNodes func() map[string]bool
	// sceneGeometry hands the view the scene cache for the cell picture.
	// Optional: nil, or a resolver answering nil, draws the schematic.
	sceneGeometry func() *domain.SceneGeometry
	// coreNodeGroups hands the view the NGRP membership for the dock strip.
	// Optional: nil lists no members under a group.
	coreNodeGroups func() map[string][]string
	// nodeRetirer retires a process_node through the engine, so a station's
	// node-list sync closes the node's demand episodes and takes its lineside
	// piles with it rather than only tombstoning the row. Optional: nil keeps
	// the plain store retire, for the lighter test constructors.
	nodeRetirer func(int64) error
	// seatsMade is told the seats a write that changes no claim made (each
	// runtime row with its seat-created row, committed:
	// processes.EnsureRuntimeRow), installed by the engine (SetSeatsMade),
	// which asks Core's seat repair about each at once; a claim write's seats
	// wait for its claims report instead (DeriveSeatsMade). Optional: nil, for
	// the lighter test constructors, tells nothing.
	seatsMade func(processNodeIDs []int64)
	// positionSeatsMade is told the seats a positions write made, with their
	// process, installed by the engine (SetPositionSeatsMade): a position is a
	// claim at Core, so they wait for the process's claims report, as a claim
	// write's do. Optional: nil tells nothing.
	positionSeatsMade func(processID int64, processNodeIDs []int64)
	// plantGeneration is the engine's counter for the two caches a node-list
	// response replaces (the scene geometry, the NGRP membership): a poll says
	// "the plant moved" without calling either resolver, since CoreNodeGroups
	// deep-copies the plant's group map under the core-node lock. Optional;
	// unset reads as 0, which is stable and so safe.
	plantGeneration func() uint64
	// loaderGeneration is the engine's counter for its copy of Core's
	// loaders, which the board's bin lists read. Optional; unset reads as 0.
	loaderGeneration func() uint64

	// bins is every station's bin list, held until the plant moves. See
	// station_bins.go.
	binsMu lockcheck.Mutex[lockorder.StationBins]
	bins   binNodes
	// binNodesChanged runs when a rebuild moves the watched names.
	binNodesChanged func()

	// curtained is every live node with the curtain interlock on, keyed by
	// (process, core node), as of process_nodes generation curtainedGen. See
	// curtainedNodes for why it is held rather than read per poll.
	curtainMu     lockcheck.Mutex[lockorder.StationCurtain]
	curtained     map[curtainKey]processes.Node
	curtainedGen  uint64
	curtainLoaded bool

	// loadTemplates is every catalog row's load template as of one catalog
	// generation (catalog.Generation), held so the view build reads the
	// catalog only after it is written. See heldLoadTemplates.
	loadTemplates atomic.Pointer[heldTemplates]

	// touched throttles the liveness write — see Touch.
	touchMu lockcheck.Mutex[lockorder.StationTouch]
	touched map[int64]touchState

	// loaderFacts is Core's loader set as the engine last held it, and
	// takeNotes why the last take left a loader Core names this Edge for
	// untaken; takePending says the last take kept a removed window for a
	// running order. See station_loader_take.go.
	loaderFacts atomic.Pointer[[]LoaderFacts]
	takeNotes   atomic.Pointer[map[string]string]
	takePending atomic.Bool
}

type touchState struct {
	status string
	at     time.Time
}

// touchThrottle is how stale last_seen_at may get while a board's stream keeps
// touching: well under anyone's sense of "is that screen alive". The column is
// shown, and nothing reaps or alarms on it.
const touchThrottle = 15 * time.Second

// NewStationService constructs a StationService over the shared *store.DB;
// the engine wires its resolvers through the Set methods.
func NewStationService(db *store.DB) *StationService {
	return &StationService{db: db}
}

// SetLoaderResolver injects the loader-aggregate resolver the view reads a
// node's Core loader through (its claim and its loader fields). The engine calls
// this once at startup with its LoaderStore.
func (s *StationService) SetLoaderResolver(r LoaderResolver) { s.loaders = r }

// SetNodeRetirer injects the engine's node retire, so a station sync that
// drops a node runs the full retire (episode closes, pile removal, pile
// zero-sends) instead of the bare store delete. The engine calls this once at
// startup.
func (s *StationService) SetNodeRetirer(r func(int64) error) { s.nodeRetirer = r }

// SetSeatsMade installs what a committed write that made seats and changed no
// claim calls with them (DeriveSeats). Installed once, at engine
// construction, before any write.
func (s *StationService) SetSeatsMade(fn func(processNodeIDs []int64)) { s.seatsMade = fn }

// SetPositionSeatsMade installs what a positions write that made seats calls
// with them and their process (writePositionRows). Installed once, at engine
// construction, before any write.
func (s *StationService) SetPositionSeatsMade(fn func(processID int64, processNodeIDs []int64)) {
	s.positionSeatsMade = fn
}

// tellSeatsMade hands the seats a committed write made to the engine
// (seatsMade); nothing for none, or with none installed.
func (s *StationService) tellSeatsMade(ids []int64) {
	if s.seatsMade != nil && len(ids) > 0 {
		s.seatsMade(ids)
	}
}

// SetPartCarriers injects the lookup of a part's carriers in Core's catalog
// that a served row's carriers and rides read. Optional; unset leaves them
// empty.
func (s *StationService) SetPartCarriers(r func(part string) ([]string, bool)) { s.partCarriers = r }

// SetBinsRowResolver injects the read of a node's row in the bins copy, from
// memory. Optional; unset reads none.
func (s *StationService) SetBinsRowResolver(r func(coreNode string) (protocol.NodeBinsRow, bool)) {
	s.binsRow = r
}

// SetPressedResolver injects the read of a seat as the presses that wait there
// leave it. Optional; unset reads the seat as it is.
func (s *StationService) SetPressedResolver(r func(*processes.RuntimeState) *processes.RuntimeState) {
	s.pressed = r
}

// asPressed is rt as the presses that wait at its seat leave it (SetPressedResolver).
func (s *StationService) asPressed(rt *processes.RuntimeState) *processes.RuntimeState {
	if s.pressed == nil {
		return rt
	}
	return s.pressed(rt)
}

// SetCarrierCatalog injects Core's payload-to-bin-type catalog, which an
// unloader tile's carriers are read from. Optional; unset leaves them empty.
func (s *StationService) SetCarrierCatalog(r func() []protocol.PayloadBinTypeInfo) {
	s.carrierCatalog = r
}

// SetBinTypeFamilies injects Core's carrier family per bin type. Optional.
func (s *StationService) SetBinTypeFamilies(r func() map[string]string) { s.binTypeFamilies = r }

// SetCoreAnswersResolver injects which ask kinds Core answers, for the doors a
// read draws only where Core will answer them. Optional.
func (s *StationService) SetCoreAnswersResolver(r func(kind string) bool) { s.coreAnswers = r }

// SetCoreNodeResolver injects the set of Core node names this edge knows, used
// to refuse a station node list that names something Core does not have.
func (s *StationService) SetCoreNodeResolver(r func() map[string]bool) { s.coreNodes = r }

// SetSceneGeometryResolver injects the scene cache the cell picture places
// its positions from. Optional; unset or nil-answering draws the schematic.
func (s *StationService) SetSceneGeometryResolver(r func() *domain.SceneGeometry) {
	s.sceneGeometry = r
}

// SetCoreNodeGroupResolver injects the NGRP membership the cell picture's
// dock strip lists. Optional; unset lists no members.
func (s *StationService) SetCoreNodeGroupResolver(r func() map[string][]string) { s.coreNodeGroups = r }

// SetPlantGenerationResolver injects the counter that says the geometry cache
// or the NGRP map has been replaced — the cell picture's two plant-side
// inputs, both replaced only by a node-list response. Read on every poll to
// build the picture's version; see domain.CellPictureVersion.
func (s *StationService) SetPlantGenerationResolver(r func() uint64) { s.plantGeneration = r }

// plantGen is the counter, or 0 when nothing wired one: an edge with no engine
// behind it (a service test), where the geometry and the groups do not move
// either, so a constant is right.
func (s *StationService) plantGen() uint64 {
	if s.plantGeneration == nil {
		return 0
	}
	return s.plantGeneration()
}

// expandGroups replaces each node group in names with the nodes standing in it,
// in the group's order, and passes every other name through.
//
// A group is never a position: it has no slot and renders nothing, so picking
// one means its nodes (a loader's windows put on a screen in one pick).
// Membership is Core's, from the last node list: the plain nodes directly in
// the group, never a lane or its slots. A group with no members, or no
// resolver, passes through. It runs once, at save: the screen holds the nodes,
// so a node added to the group later reaches it when the group is picked again.
// PIN: TestSetNodes_ExpandsAGroupToItsNodes
func (s *StationService) expandGroups(names []string) []string {
	if s.coreNodeGroups == nil {
		return names
	}
	groups := s.coreNodeGroups()
	out := make([]string, 0, len(names))
	for _, name := range names {
		if members := groups[strings.TrimSpace(name)]; len(members) > 0 {
			out = append(out, members...)
			continue
		}
		out = append(out, name)
	}
	return out
}

// SetEdgeStationUID records this Edge's own identity, scoping the bins
// feed's loader-window watch to the loaders Core assigned to it.
func (s *StationService) SetEdgeStationUID(uid string) { s.edgeStationUID = uid }

// GroupMembers is the group membership expandGroups applies: NGRP name to the
// plain nodes directly in it. Empty with no resolver wired.
func (s *StationService) GroupMembers() map[string][]string {
	if s.coreNodeGroups == nil {
		return map[string][]string{}
	}
	return s.coreNodeGroups()
}

// ErrPositionOfOtherProcess rejects a station node list naming a slot that is
// already a live position of a different process (and no loader's window set
// names it). Like ErrUnknownCoreNodes it is bad input, not a server fault.
var ErrPositionOfOtherProcess = errors.New("already a position of another process")

// otherProcessPositionError carries the slot and the process holding it, and
// matches ErrPositionOfOtherProcess under errors.Is.
type otherProcessPositionError struct {
	name, process string
}

func (e *otherProcessPositionError) Error() string {
	return fmt.Sprintf("%q is already a position of process %s — a slot can be modelled by only one process unless a loader's window set names it",
		e.name, e.process)
}

func (e *otherProcessPositionError) Is(target error) bool {
	return target == ErrPositionOfOtherProcess
}

// ErrPositionOnAScreen rejects a list of a process's positions on no screen
// (SetLoosePositions) naming a position one of the process's screens holds.
// Like the two refusals beside it, it is bad input, and the whole save is
// refused before a row moves. One direction only: a screen's own list naming a
// position on no screen adopts it (SetNodes), which is how a screen hung on a
// press later takes the positions set up before it; the loose list taking a
// position off a screen the floor works from, as a side effect of an edit made
// elsewhere, is refused by name.
// PIN: TestStation_SetLoosePositions_RefusesANameOnAScreen
var ErrPositionOnAScreen = errors.New("a position on a screen")

// positionOnScreenError carries the position and the screen holding it, and
// matches ErrPositionOnAScreen under errors.Is.
type positionOnScreenError struct {
	name, screen string
}

func (e *positionOnScreenError) Error() string {
	return fmt.Sprintf("%s is on %s; take it off there first", e.name, e.screen)
}

func (e *positionOnScreenError) Is(target error) bool {
	return target == ErrPositionOnAScreen
}

// ErrUnknownCoreNodes rejects a station node list naming something that is not a
// Core node.
var ErrUnknownCoreNodes = errors.New("not a Core node")

// unknownCoreNodes returns the names Core does not know, or nil when the check
// cannot be made: process_nodes are matched by core_node_name everywhere, so a
// name Core lacks (a pasted group label) resolves to nothing and renders on no
// board. It fails open with no resolver wired, and on an empty set (an Edge
// that has not had its first node list would otherwise lock config out just
// when someone is fixing it). Names are compared bare: Engine.SetCoreNodes
// strips Core's display-only "Group.Child" form at ingestion.
// PIN: TestSetNodes_RejectsANameCoreDoesNotHave, TestSetNodes_NoResolverAcceptsAnything, TestSetNodes_EmptyCacheAcceptsAnything
func (s *StationService) unknownCoreNodes(names []string) []string {
	if s.coreNodes == nil {
		return nil
	}
	known := s.coreNodes()
	if len(known) == 0 {
		return nil
	}
	var bad []string
	for _, n := range names {
		if !known[n] {
			bad = append(bad, n)
		}
	}
	return bad
}

// livePositionsOfOtherProcesses maps each core_node_name held by a LIVE
// process_node row of a live process other than excludeProcessID to that
// process's name (the first such row, in list order). A name absent from the
// map has no other holder — including the tombstone-only case, where re-adding
// under the same name is exactly the recovery, and a node of a process whose
// row is gone, which is retired (processes.LivePositionsOfOtherProcesses). One
// read, so a save checks every new name against it rather than reading once
// per name.
func (s *StationService) livePositionsOfOtherProcesses(excludeProcessID int64) (map[string]string, error) {
	return processes.LivePositionsOfOtherProcesses(s.db.DB, excludeProcessID)
}

// LoaderHolds reports whether a Core-owned loader's window/position set names
// coreNodeName — the shared-window exception to the one-process-per-slot rule.
// An unwired resolver or a clean miss is false: no loader, no exception.
// Exported for the node list the positions checklist reads, so the page greys
// out every name SetNodes would refuse as another process's. It greys one kind
// more, which SetNodes accepts: a node another station claims
// (protocol.NodeInfo.ClaimedBy).
func (s *StationService) LoaderHolds(coreNodeName string) bool {
	if s.loaders == nil || coreNodeName == "" {
		return false
	}
	l, err := s.loaders.LoaderForNode(domain.NodeID(coreNodeName))
	if err != nil || l == nil {
		return false
	}
	return l.Contains(domain.NodeID(coreNodeName))
}

// CoreBoardProcesses is the set of processes whose boards Core runs (a
// loader's or an unloader's): those with at least one position, and every
// position a Core loader's window, held by one now (LoaderHolds) or before
// (Node.LoaderWindow, the take's mark), so a window Core removes leaves the
// page the loader's (CoreLoaderChanges says so). A process with one press
// position among loader windows is a press; one with no position is a
// loader's only when a screen names a loader (links, ScreenLoaderLinks).
// nodes is every live position (ProcessService.ListNodes); with no resolver
// only a marked position counts. A process absent from the map is false.
func (s *StationService) CoreBoardProcesses(nodes []processes.Node, links map[int64][]string) map[int64]bool {
	out := map[int64]bool{}
	for _, n := range nodes {
		held, seen := out[n.ProcessID]
		if seen && !held {
			continue
		}
		out[n.ProcessID] = n.LoaderWindow || s.LoaderHolds(n.CoreNodeName)
	}
	for pid, held := range out {
		if !held {
			delete(out, pid)
		}
	}
	positioned := map[int64]bool{}
	for _, n := range nodes {
		positioned[n.ProcessID] = true
	}
	for pid, keys := range links {
		if len(keys) > 0 && !positioned[pid] {
			out[pid] = true
		}
	}
	return out
}

// ScreenLoaderLinks is each process's screens' Core loaders: the loader keys
// its screens were made or taken for (operator_stations.core_loader_key), in
// screen order. One read.
func (s *StationService) ScreenLoaderLinks() (map[int64][]string, error) {
	rows, err := s.db.Query(`SELECT process_id, core_loader_key FROM operator_stations
		WHERE core_loader_key <> '' ORDER BY process_id, sequence, id`)
	if err != nil {
		return nil, fmt.Errorf("screen loader links: %w", err)
	}
	defer rows.Close()
	out := map[int64][]string{}
	for rows.Next() {
		var pid int64
		var key string
		if err := rows.Scan(&pid, &key); err != nil {
			return nil, fmt.Errorf("screen loader links: %w", err)
		}
		if !slices.Contains(out[pid], key) {
			out[pid] = append(out[pid], key)
		}
	}
	return out, rows.Err()
}

// CoreLoaderPick is which Edge Core names for one loader a process works, as
// the process's page says it in one line.
type CoreLoaderPick struct {
	Key  string `json:"key"`
	Name string `json:"name"`
	// Case is "here" (Core names this Edge), "elsewhere" (another Edge) or
	// "none" (no Edge picked: set on Core, under Loaders).
	Case string `json:"case"`
	// Edge is the other Edge's name, for "elsewhere".
	Edge string `json:"edge,omitempty"`
	// Note is why the Edge left a loader Core names it for untaken
	// (LoaderTakeNote); empty when nothing stands in the way.
	Note string `json:"note,omitempty"`
	// Gone: Core no longer sends this loader; a screen here still names it.
	Gone bool `json:"gone,omitempty"`
}

// CoreLoaderChange is what Core changed on a loader's process's loaders that
// the process's screens do not show yet, as the process's page says it, and
// which Edge Core names for each of its loaders.
type CoreLoaderChange struct {
	// Added is each window or home of the process's loaders that is no live
	// position of any process on this Edge, in the loaders' order: Core added
	// it, and a screen has not taken it. A board draws only its screen's
	// positions, so it has no tile until one does. The take puts on what it
	// can (station_loader_take.go); what is left is here.
	Added []string `json:"added,omitempty"`
	// Removed is each position of the process a loader held and none holds
	// now, or that a loader Core names another Edge for holds, in the
	// process's order: Core removed it. The take takes these off; one still
	// here is kept by a running order (Kept), or on no screen.
	Removed []string `json:"removed,omitempty"`
	// Kept is the Removed positions a running order keeps: disabled, on their
	// screen until the order ends, then taken off.
	Kept []string `json:"kept,omitempty"`
	// Loaders is which Edge Core names for each loader the process works.
	Loaders []CoreLoaderPick `json:"loaders,omitempty"`
}

// CoreLoaderChanges is, per process Core runs the boards of (boards), what
// Core added to or removed from its loaders that its screens do not show, and
// which Edge Core names for each. Its loaders hold one of its positions now or
// are named by its screens (links). A window is added when it is no live
// position anywhere here; a loader Core names another Edge for adds nothing.
// A dedicated loader's buffer spots are not added: the board reads them from
// the loader (Loader.BoardWindows), so counting them would leave a line on a
// correct page. No statement of its own.
func (s *StationService) CoreLoaderChanges(nodes []processes.Node, boards map[int64]bool, links map[int64][]string) map[int64]CoreLoaderChange {
	out := map[int64]CoreLoaderChange{}
	if len(boards) == 0 {
		return out
	}
	positions := make(map[string]bool, len(nodes))
	for _, n := range nodes {
		positions[n.CoreNodeName] = true
	}
	per := map[int64]*processLoaders{}
	var order []int64
	proc := func(pid int64) *processLoaders {
		p := per[pid]
		if p == nil {
			p = &processLoaders{}
			per[pid] = p
			order = append(order, pid)
		}
		return p
	}
	for _, n := range nodes {
		if !boards[n.ProcessID] {
			continue
		}
		p := proc(n.ProcessID)
		var l *domain.Loader
		if s.loaders != nil && n.CoreNodeName != "" {
			l, _ = s.loaders.LoaderForNode(domain.NodeID(n.CoreNodeName))
		}
		held := l != nil && l.Contains(domain.NodeID(n.CoreNodeName))
		elsewhere := false
		if held {
			if f, ok := s.loaderFact(string(l.ID())); ok {
				elsewhere = f.Case == LoaderCaseElsewhere
			}
			if !slices.Contains(p.keys, string(l.ID())) {
				p.keys = append(p.keys, string(l.ID()))
				p.loaders = append(p.loaders, l)
			}
		}
		if (!held && n.LoaderWindow) || elsewhere {
			p.removed = append(p.removed, n.CoreNodeName)
			if !n.Enabled {
				p.kept = append(p.kept, n.CoreNodeName)
			}
		}
	}
	for pid, keys := range links {
		if !boards[pid] {
			continue
		}
		p := proc(pid)
		for _, k := range keys {
			if !slices.Contains(p.keys, k) {
				p.keys = append(p.keys, k)
			}
		}
	}
	for _, pid := range order {
		if c := s.loaderChangeOf(per[pid], positions); len(c.Added) > 0 || len(c.Removed) > 0 || len(c.Loaders) > 0 {
			out[pid] = c
		}
	}
	return out
}

// processLoaders is one process's loaders as CoreLoaderChanges gathers them:
// the loaders holding its positions, every loader key it works, and the
// positions Core removed (kept: those a running order keeps).
type processLoaders struct {
	loaders []*domain.Loader
	keys    []string
	removed []string
	kept    []string
}

// loaderChangeOf is one process's change: the windows of its loaders that are
// no position here (none of a loader Core names another Edge for), what Core
// removed, and one pick line per loader.
func (s *StationService) loaderChangeOf(p *processLoaders, positions map[string]bool) CoreLoaderChange {
	var c CoreLoaderChange
	named := map[string]bool{}
	for _, l := range p.loaders {
		if f, ok := s.loaderFact(string(l.ID())); ok && f.Case == LoaderCaseElsewhere {
			continue
		}
		for _, w := range l.BoardWindows() {
			name := string(w)
			if positions[name] || named[name] {
				continue
			}
			named[name] = true
			c.Added = append(c.Added, name)
		}
	}
	c.Removed, c.Kept = p.removed, p.kept
	for _, k := range p.keys {
		c.Loaders = append(c.Loaders, s.loaderPick(k))
	}
	return c
}

// loaderPick is one loader's line on its process's page, from the held set.
func (s *StationService) loaderPick(key string) CoreLoaderPick {
	f, ok := s.loaderFact(key)
	if !ok {
		return CoreLoaderPick{Key: key, Name: key, Case: "none", Gone: true}
	}
	pick := CoreLoaderPick{Key: key, Name: f.Name, Case: "none"}
	if strings.TrimSpace(pick.Name) == "" {
		pick.Name = key
	}
	switch f.Case {
	case LoaderCaseHere:
		pick.Case = "here"
		pick.Note = s.LoaderTakeNote(key)
	case LoaderCaseElsewhere:
		pick.Case = "elsewhere"
		pick.Edge = edgeName(f)
	}
	return pick
}

// carriersOf is the nil-safe read of a part's carriers: known is false with
// no lookup or no catalog, and then nothing is said of the part's bins.
func (s *StationService) carriersOf(part string) (carriers []string, known bool) {
	if s.partCarriers == nil {
		return nil, false
	}
	return s.partCarriers(part)
}

// SetKeepStagedResolver injects the keep-staged keeper's word per line (the
// engine's KeepStagedNote) so BuildView can render its chip. Optional; unset
// leaves KeepStagedNote empty.
func (s *StationService) SetKeepStagedResolver(r func(coreNodeName string) domain.KeepStagedWord) {
	s.keepStaged = r
}

// SetUnloaderAskResolver injects the pending U1 note per unloader window (the
// engine's UnloaderAskNote) so BuildView can put it on the window's card.
// Optional; unset leaves AskPending empty.
func (s *StationService) SetUnloaderAskResolver(r func(coreNodeName string) string) {
	s.unloaderAsk = r
}

// SetCoreWaitResolver injects the engine's reading of a line's orders for one
// sent and not yet taken by Core (coreWaitAt), so the card, a second REQUEST
// and CANCEL answer alike. Optional; unset leaves CoreWait nil.
func (s *StationService) SetCoreWaitResolver(r func(*processes.NodeClaim, int64, []domain.Order, *processes.NodeTask) *domain.CoreWait) {
	s.coreWait = r
}

// SetWorksLineResolver injects the engine's answer to whether an order works
// its line (worksTheCell), so a card's button is held by the orders a REQUEST
// is refused for and no others. Optional.
func (s *StationService) SetWorksLineResolver(r func(*domain.Order, *processes.NodeClaim) bool) {
	s.worksLine = r
}

// SetOldOrdersResolver injects the engine's answer to which of a process's live
// orders a changeover is still clearing (OldOrdersAt), by which its RELEASE
// doors refuse them. Optional.
func (s *StationService) SetOldOrdersResolver(r func(co *processes.Changeover, live []orders.Order) (map[int64]string, error)) {
	s.oldOrdersAt = r
}

// oldOrders is the orders among live that co, the process's open changeover or
// its last, is still clearing, by id with their positions.
// PIN: TestChangeoverStart_NoReleaseWhileCoreActs, TestChangeoverStart_ARefusedActOffersTheStagedRobotsReleaseAgain
func (s *StationService) oldOrders(co *processes.Changeover, live []orders.Order) (map[int64]string, error) {
	if s.oldOrdersAt == nil || co == nil || len(live) == 0 {
		return nil, nil
	}
	return s.oldOrdersAt(co, live)
}

// ── Cross-aggregate orchestrations ──────────────────────────────────

// SetNodes syncs a station's process_nodes to the given core node names
// (setPositions). A removed position with an active order is disabled rather
// than retired, so the order is not orphaned; kept names those, in the
// station's order, so the save does not report "ok" for positions still
// there. Empty when every removal retired.
// PIN: TestStation_SetNodesDisablesRatherThanDeletesWhenOrdersActive, TestStation_SetNodesNamesThePositionsItCouldOnlyDisable
func (s *StationService) SetNodes(stationID int64, nodeNames []string) (kept []string, err error) {
	// Every exit publishes, a failed one too: setPositions writes row by row,
	// so a failure half way leaves rows moved, and a stale cell picture is
	// worse than one extra fetch (processes.BumpNodeGeneration).
	defer processes.BumpNodeGeneration()

	station, err := s.db.GetLiveOperatorStation(stationID)
	if err != nil {
		return nil, err
	}
	return s.setPositions(station.ProcessID, stationID, nodeNames)
}

// SetLoosePositions is SetNodes for a process's positions on no screen
// (operator_station_id IS NULL), through the same body (setPositions with no
// station); kept is SetNodes' kept. A press is set up before anyone hangs a
// screen on it, and its positions exist from the setup (the styles and the
// routing set name them); a screen added later adopts them in place. Its one
// refusal of its own: a position on one of the process's screens
// (ErrPositionOnAScreen).
func (s *StationService) SetLoosePositions(processID int64, nodeNames []string) (kept []string, err error) {
	// Every exit publishes, as SetNodes' does and for its reason.
	defer processes.BumpNodeGeneration()

	if _, err := s.db.GetLiveProcess(processID); err != nil {
		return nil, err
	}
	return s.setPositions(processID, 0, nodeNames)
}

// onNoScreen is the positions of nodes that no screen holds, in nodes' order:
// a derived seat is no position (processes.Node.Derived), so the loose save
// neither lists nor retires one.
// PIN: TestLooseSave_LeavesADerivedSeat
func onNoScreen(nodes []processes.Node) []processes.Node {
	var out []processes.Node
	for _, n := range nodes {
		if n.OperatorStationID == nil && !n.Derived {
			out = append(out, n)
		}
	}
	return out
}

// onAScreen is the loose write's own refusal: the first name of clean that is
// one of the process's positions on a screen, said with the screen's name.
// Read from byCoreName (the process read setPositions already made), so it
// costs no statement.
func onAScreen(clean []string, byCoreName map[string]processes.Node) error {
	for _, name := range clean {
		n, ours := byCoreName[name]
		if !ours || n.OperatorStationID == nil {
			continue
		}
		screen := n.StationName
		if screen == "" {
			screen = fmt.Sprintf("screen %d", *n.OperatorStationID)
		}
		return &positionOnScreenError{name: name, screen: screen}
	}
	return nil
}

// setPositions is the one replace both writes are: the positions of one
// screen (stationID) or the process's positions on no screen (stationID 0),
// made to match nodeNames. It returns the removed positions it could only
// disable.
func (s *StationService) setPositions(processID, stationID int64, nodeNames []string) ([]string, error) {
	// owned is what this write owns (the station's rows, or the process's on
	// no screen): only these may be detached by the removal pass, which over
	// the whole process would take sibling stations' nodes.
	var owned []processes.Node
	if stationID != 0 {
		var err error
		if owned, err = s.db.ListProcessNodesByStation(stationID); err != nil {
			return nil, err
		}
	}

	// byCoreName is every node of the process: reuse-or-create is decided
	// process-wide, so a node already modelled here (on no screen, or a
	// sibling station's) is adopted, never made twice.
	// PIN: TestStation_SetNodes_AdoptsOrphanInsteadOfDuplicating
	processNodes, err := s.db.ListProcessNodesByProcess(processID)
	if err != nil {
		return nil, err
	}
	byCoreName := map[string]processes.Node{}
	for _, n := range processNodes {
		byCoreName[n.CoreNodeName] = n
	}
	if stationID == 0 {
		owned = onNoScreen(processNodes)
	}

	clean, desired := s.wantedNames(nodeNames)

	// The whole save is refused, not the bad names dropped: a wholesale
	// replace that wrote part would report success for a list no one asked for.
	// PIN: TestStation_SetLoosePositions_RefusesWholeLikeAScreen
	if bad := s.unknownCoreNodes(clean); len(bad) > 0 {
		return nil, fmt.Errorf("%w: %s — if it was just created on Core, sync nodes and try again",
			ErrUnknownCoreNodes, strings.Join(bad, ", "))
	}

	// The loose write takes nothing off a screen, checked before any row is
	// written; a station's write moves a sibling's position instead
	// (writePositionRows).
	if stationID == 0 {
		if err := onAScreen(clean, byCoreName); err != nil {
			return nil, err
		}
	}

	// One slot, one process: two rows for one slot count one window twice.
	// Excepted: a name a Core loader's window set holds (a shared window), and
	// this process's own row. Read once, only for a name new to the process.
	// PIN: TestSetNodes_RefusesALivePositionOfAnotherProcess
	var otherHolders map[string]string
	for _, name := range clean {
		if _, ours := byCoreName[name]; ours {
			continue
		}
		if otherHolders == nil {
			if otherHolders, err = s.livePositionsOfOtherProcesses(processID); err != nil {
				return nil, err
			}
		}
		other, held := otherHolders[name]
		if !held {
			continue
		}
		if s.LoaderHolds(name) {
			continue
		}
		return nil, &otherProcessPositionError{name: name, process: other}
	}

	if err := s.writePositionRows(processID, stationID, clean, byCoreName); err != nil {
		return nil, err
	}

	// A position is not also a routing row: a name the routing set holds that
	// becomes a position leaves the set (the other direction is
	// processes.ErrRoutingNodeIsPosition). Only names new to the process can
	// collide, so a re-save issues nothing here.
	// PIN: TestSetNodes_DropsARoutingRowThatBecomesAPosition
	args := []any{processID}
	for _, name := range clean {
		if _, ours := byCoreName[name]; !ours {
			args = append(args, name)
		}
	}
	if len(args) > 1 {
		if _, err := s.db.Exec(`DELETE FROM process_routing_nodes WHERE process_id = ? AND core_node_name IN (`+
			strings.TrimSuffix(strings.Repeat("?, ", len(args)-1), ", ")+`)`, args...); err != nil {
			return nil, err
		}
	}

	return s.releaseRemovedPositions(processID, owned, desired)
}

// writePositionRows is setPositions' write: each name of clean, in order, on
// the station (or on no screen for stationID 0), adopting the process's own
// row for it (byCoreName) or creating one. The rows whose node a Core loader
// holds are then marked loader windows (as the take marks what it reads): a
// window put on a screen now is known as one when Core removes it later. Each
// row given its seat here (a new row, or an adopted one that had none) is a
// seat made, told to the engine with its process as the write ends
// (positionSeatsMade), an error part way included: each seat committed with
// its own row.
// PIN: TestSeatRepair_EveryDoorThatMakesASeatAsksForIt
func (s *StationService) writePositionRows(processID, stationID int64, clean []string, byCoreName map[string]processes.Node) error {
	// The screen every row of the list is written onto: the station, or NULL
	// for the loose write (database/sql writes a nil any as NULL).
	var screen any
	var screenID *int64
	if stationID != 0 {
		screen, screenID = stationID, &stationID
	}
	var windows, made []int64
	defer func() {
		if s.positionSeatsMade != nil && len(made) > 0 {
			s.positionSeatsMade(processID, made)
		}
	}()
	for i, name := range clean {
		if n, exists := byCoreName[name]; exists {
			if !n.LoaderWindow && s.LoaderHolds(name) {
				windows = append(windows, n.ID)
			}
			// Adopt in place: UNIQUE(process_id, core_node_name) gives a node
			// one row per process, so finding it on another station is a move.
			// Re-point, re-sequence, re-enable.
			if stationID != 0 {
				if n.OperatorStationID == nil {
					log.Printf("station: adopting orphaned process_node %d (%s) onto station %d", n.ID, name, stationID)
				} else if *n.OperatorStationID != stationID {
					log.Printf("station: moving process_node %d (%s) from station %d to station %d", n.ID, name, *n.OperatorStationID, stationID)
				}
			}
			// A derived seat a person names becomes a position (derived=0).
			if _, err := s.db.Exec(`UPDATE process_nodes SET operator_station_id=?, sequence=?, enabled=1, derived=0,
				updated_at=datetime('now') WHERE id=?`, screen, i+1, n.ID); err != nil {
				return err
			}
			// A row that has no seat (the process-node API makes none:
			// ProcessService.CreateNode) gets it here.
			seat, err := s.ensureSeat(n.ID)
			if err != nil {
				return err
			}
			if seat {
				made = append(made, n.ID)
			}
			continue
		}
		id, err := s.db.CreateProcessNode(processes.NodeInput{
			ProcessID:         processID,
			OperatorStationID: screenID,
			CoreNodeName:      name,
			Name:              name,
			Sequence:          i + 1,
			Enabled:           true,
		})
		if err != nil {
			return err
		}
		// A row just made has no seat (process_nodes ids are never reused),
		// so its seat is made here.
		if _, err := s.db.EnsureProcessNodeRuntime(id); err != nil {
			return err
		}
		made = append(made, id)
		if s.LoaderHolds(name) {
			windows = append(windows, id)
		}
	}
	return s.db.MarkProcessNodesLoaderWindow(windows)
}

// ensureSeat is EnsureProcessNodeRuntime for a row that may have no seat,
// reporting whether it made one (processes.EnsureRuntimeRow): one read when
// the row has its seat, as EnsureProcessNodeRuntime's.
func (s *StationService) ensureSeat(processNodeID int64) (made bool, err error) {
	if _, err := s.db.GetProcessNodeRuntime(processNodeID); !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	return processes.EnsureRuntimeRow(s.db.DB, processNodeID, true)
}

// wantedNames is how SetNodes and SetLoosePositions read a list: groups
// expanded, names trimmed, blanks and repeats dropped, order kept.
// RemovalImpact and LooseRemovalImpact read it the same way, so the warning
// is about the save the same list makes.
func (s *StationService) wantedNames(nodeNames []string) ([]string, map[string]bool) {
	clean := make([]string, 0, len(nodeNames))
	desired := map[string]bool{}
	for _, name := range s.expandGroups(nodeNames) {
		name = strings.TrimSpace(name)
		if name != "" && !desired[name] {
			desired[name] = true
			clean = append(clean, name)
		}
	}
	return clean, desired
}

// releaseRemovedPositions is setPositions' removal pass: every position the
// write owned (a station's, or the process's on no screen) that the new list
// leaves out is retired, unless it has an active order — that one can only be
// disabled, because retiring it would orphan the order. Those kept positions
// are returned by name, in owned's order (sequence), so the save's reply can
// say which positions are still there. A position its process's live claims
// name is kept as a derived seat (processes.DemoteNode), its cart with it.
// The claims are read once (processes.ClaimSeatProcesses), only when a
// position is taken off; another process whose claims name it gets its seat
// in the same save (DeriveSeats), the slot being free.
// PIN: TestLooseSave_KeepsAClaimedBackRow
// PIN: TestSeat_ASaveThatReleasesASlotSeatsTheClaimsWaitingOnIt
func (s *StationService) releaseRemovedPositions(processID int64, owned []processes.Node, desired map[string]bool) ([]string, error) {
	var kept []string
	var seats map[string][]int64
	var waiting []int64
	for _, n := range owned {
		if desired[n.CoreNodeName] {
			continue
		}
		active, err := s.db.ListActiveOrdersByProcessNode(n.ID)
		if err != nil {
			return nil, err
		}
		if len(active) > 0 {
			if _, err := s.db.Exec(`UPDATE process_nodes SET enabled=0, updated_at=datetime('now') WHERE id=?`, n.ID); err != nil {
				return nil, err
			}
			kept = append(kept, n.CoreNodeName)
			continue
		}
		if seats == nil {
			if seats, err = processes.ClaimSeatProcesses(s.db.DB, processID); err != nil {
				return nil, err
			}
		}
		ours := false
		for _, pid := range seats[n.CoreNodeName] {
			if pid == processID {
				ours = true
			} else if !slices.Contains(waiting, pid) {
				waiting = append(waiting, pid)
			}
		}
		if ours {
			if err := processes.DemoteNode(s.db.DB, n.ID); err != nil {
				return nil, err
			}
			continue
		}
		if s.nodeRetirer != nil {
			if err := s.nodeRetirer(n.ID); err != nil {
				return nil, err
			}
		} else if err := s.db.DeleteProcessNode(n.ID); err != nil {
			return nil, err
		}
	}
	// The save is written; a waiting process that fails is logged, and boot's
	// pass (DeriveAllSeats) seats it.
	for _, pid := range waiting {
		if err := s.DeriveSeats(pid); err != nil {
			log.Printf("seats: %v", err)
		}
	}

	return kept, nil
}

// BuildView assembles the operator-station view: stations, processes, claims
// and lineside. ctx is checked before the build and per tile, so a build whose
// requester has gone stops within one tile: the Edge runs every statement on
// one connection (store.Open: SetMaxOpenConns(1)), and an abandoned build
// holds it against work someone is waiting on. Per tile, not per query, needs
// no ctx through the store's calls.
// Scar: service-buildview-orphan-builds
func (s *StationService) BuildView(ctx context.Context, stationID int64) (*store.OperatorStationView, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	view, last, err := s.newStationView(stationID)
	if err != nil {
		return nil, err
	}
	process := &view.Process

	nodes, nodeTaskMap, childOf, err := s.adoptChangeoverParticipants(stationID, view.ActiveChangeover)
	if err != nil {
		return nil, err
	}
	b := s.prefetchBoardData(process, nodes, nodeTaskMap, last)
	// The board's own node rows, for the curtain points: a paired position
	// that is also on this board is read from here rather than from the
	// plant-wide set.
	stationNodes := make(map[curtainKey]processes.Node, len(nodes))
	for _, n := range nodes {
		stationNodes[curtainKey{n.ProcessID, n.CoreNodeName}] = n
	}
	for _, node := range nodes {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		tile := s.buildNodeTile(node, process, b, childOf, nodeTaskMap)
		tile.CurtainPoints = s.curtainPoints(node, b, stationNodes)
		view.Nodes = append(view.Nodes, tile)
	}

	// The line's auto-reorder switch, where Processes shows it on the station:
	// the line's setting, read with the process row.
	if process.AutoReorderSwitchHMI {
		view.AutoReorderSwitch = &domain.StationAutoReorderSwitch{On: process.AutoReorderOff() == nil}
	}
	rows, claims := s.servedPass(view.Nodes)
	view.Serves = rows
	view.StageTwoBanner = s.stageTwoBannerRows(view.Nodes, rows, claims)
	view.Family = s.familiesForBoard(view.Nodes)
	// After the served pass: it stamps a stage 2's partial and full parts.
	view.LoadTemplates = s.loadTemplatesForBoard(view.Nodes)
	s.stampBinParts(view.Nodes)

	return view, nil
}

// familiesForBoard is the view's Family: Core's carrier family per bin type, only on a
// board where some tile offers carriers, so every other board's poll carries none.
// Read from memory: no statement.
func (s *StationService) familiesForBoard(tiles []store.StationNodeView) map[string]string {
	if s.binTypeFamilies == nil {
		return nil
	}
	for i := range tiles {
		if l := tiles[i].Loader; l != nil && len(l.Carriers) > 0 {
			return s.binTypeFamilies()
		}
	}
	return nil
}

// loadTemplatesForBoard is the view's LoadTemplates: the load template of each
// part the board's load modal can open on, so a tap opens it with no request
// (the HMI's link may be Wi-Fi that cannot carry one in time). Those parts are
// a loader tile's own (an unloader's are cleared, never loaded) and a stage
// 2's partial and full parts (PARTIAL ON, FULL ON). Nil on a board with none;
// a part the catalog has no row for is left out. No statement between catalog
// writes (heldLoadTemplates).
// PIN: TestLoadTemplatesForBoard
func (s *StationService) loadTemplatesForBoard(tiles []store.StationNodeView) map[string]domain.LoadTemplate {
	var codes []string
	for i := range tiles {
		l := tiles[i].Loader
		if l == nil {
			continue
		}
		if !l.ActsAsUnloader() {
			for _, p := range l.Parts {
				codes = append(codes, p.Code)
			}
		}
		codes = append(codes, l.PartialParts...)
		codes = append(codes, l.FullParts...)
	}
	if len(codes) == 0 {
		return nil
	}
	all := s.heldLoadTemplates()
	out := make(map[string]domain.LoadTemplate, len(codes))
	for _, c := range codes {
		if t, ok := all[c]; ok {
			out[c] = t
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// PartRatio is a part's UOP ratio from this Edge's catalog copy
// (protocol.UOPRatio over its template lines), held between catalog writes
// (heldLoadTemplates: no statement between them), and 0 when the copy has no
// row for it, where the caller keeps the ratio it has. Readers: the engine's
// seat draw (Engine.seatRatio) and the view's bin ratios (stampBinParts).
func (s *StationService) PartRatio(code string) int {
	t, ok := s.heldLoadTemplates()[code]
	if !ok {
		return 0
	}
	return protocol.UOPRatio(t.Items)
}

// PartRatioOn is PartRatio with the catalog copy, when it must be read, read
// on q: a count's transaction, which holds the database's one connection.
// A copy that cannot be read is an error.
func (s *StationService) PartRatioOn(q catalogQuerier, code string) (int, error) {
	held, err := s.heldLoadTemplatesOn(q)
	t, ok := held[code]
	if err != nil || !ok {
		return 0, err
	}
	return protocol.UOPRatio(t.Items), nil
}

// stampBinParts sets, where the bin bound at a tile (RuntimeState.SeatPart) is
// a part the claim does not take (NodeClaim.Takes, the rule auto-reorder reads
// through RuntimeState.RecordsOtherPart), its BinPart, so the board names what
// the bin holds and the part the position needs (a loader tile's board reads
// its bin_state); and, where the bin's part is not the claim's primary, an
// allowed alternate included, its BinRatio when that part's ratio differs from
// the claim's (PartRatio), so the board shows the bin at its own part's ratio.
// Every other tile carries neither, so a view whose bins are their claims'
// parts is what it was. The catalog copy is read only for such a tile.
// PIN: TestStampBinRatios
func (s *StationService) stampBinParts(tiles []store.StationNodeView) {
	for i := range tiles {
		c, rt := tiles[i].ActiveClaim, tiles[i].Runtime
		if c == nil || rt == nil {
			continue
		}
		part := rt.SeatPart(c.PayloadCode)
		if part == "" || part == c.PayloadCode {
			continue
		}
		if tiles[i].Loader == nil && !c.Takes(part) {
			tiles[i].BinPart = part
		}
		if r := s.PartRatio(part); r > 0 && r != max(c.PiecesPerCycle, 1) {
			tiles[i].BinRatio = r
		}
	}
}

// heldTemplates is every catalog row's load template, as of one catalog
// generation.
type heldTemplates struct {
	gen    uint64
	byCode map[string]domain.LoadTemplate
}

// heldLoadTemplates is every catalog row's load template by payload code,
// read again only when the catalog has been written since (catalog.Generation):
// one statement on the first build after a write, none on the next. A failed
// read is not held: this build carries no templates (the modal falls back to
// its manifest read) and the next build reads again. Two builds that find it
// stale together both read; the later store wins, and both read the same rows.
func (s *StationService) heldLoadTemplates() map[string]domain.LoadTemplate {
	held, err := s.heldLoadTemplatesOn(s.db.DB)
	if err != nil {
		log.Printf("station view: %v", err)
	}
	return held
}

// catalogQuerier is the database or a transaction, for the catalog read.
type catalogQuerier interface {
	Query(query string, args ...any) (*sql.Rows, error)
}

// heldLoadTemplatesOn is heldLoadTemplates reading the catalog on q when the
// copy held is stale.
func (s *StationService) heldLoadTemplatesOn(q catalogQuerier) (map[string]domain.LoadTemplate, error) {
	gen := catalog.Generation()
	if held := s.loadTemplates.Load(); held != nil && held.gen == gen {
		return held.byCode, nil
	}
	rows, err := catalog.ListCatalog(q)
	if err != nil {
		return nil, fmt.Errorf("read the payload catalog for the load templates: %w", err)
	}
	byCode := make(map[string]domain.LoadTemplate, len(rows))
	for _, r := range rows {
		byCode[r.Code] = domain.LoadTemplate{UOPCapacity: r.UOPCapacity, Items: r.TemplateLines()}
	}
	s.loadTemplates.Store(&heldTemplates{gen: gen, byCode: byCode})
	return byCode, nil
}

// curtainKey names a process_node by what a claim's pairing names it by: the
// core node, within the claim's process.
type curtainKey struct {
	processID int64
	coreNode  string
}

// curtainPoints resolves the curtained nodes a tile's release sends a robot
// into: its own node and its claim's paired positions, the claim read as the
// release verbs read it (store.ActiveStyleFirst). Nil when none is curtained.
// The claim's own flag decides whether the tile is gated, as the gate reads
// it: a claim not requiring the curtain, or none, renders ungated whatever the
// node says. No statement on an ordinary poll: an off-board paired position (a
// press-index back position) comes from curtainedNodes.
func (s *StationService) curtainPoints(node processes.Node, b *boardData, board map[curtainKey]processes.Node) []domain.CurtainPoint {
	var out []domain.CurtainPoint
	claim, ok := b.activeClaims[node.CoreNodeName]
	if !ok {
		claim, ok = b.targetClaims[node.CoreNodeName]
	}
	if !ok || !claim.CurtainRequired {
		return nil
	}
	add := func(n processes.Node) {
		if n.CurtainEnabled {
			out = append(out, domain.CurtainPoint{
				Node: n.Name, PLCName: n.CurtainPLCName, TagName: n.CurtainTagName, SafeValue: n.CurtainSafeValue,
			})
		}
	}
	add(node)
	if node.CoreNodeName == "" {
		return out
	}
	seen := map[string]bool{node.CoreNodeName: true}
	for _, name := range claim.ExtensionPositions() {
		if seen[name] {
			continue
		}
		seen[name] = true
		key := curtainKey{node.ProcessID, name}
		if n, onBoard := board[key]; onBoard {
			add(n)
			continue
		}
		if n, curtained := s.curtainedNodes()[key]; curtained {
			add(n)
		}
	}
	return out
}

// curtainedNodes is every live node with the interlock on, held between polls
// and re-read when processes.NodeGeneration moves (every writer of
// process_nodes bumps it; store/processes/node_generation_drift_test.go holds
// the list), rather than read per poll for a setting an engineer changes
// rarely. The generation is taken before the read, so a write racing it
// leaves the set stale for the next poll. A failed read is not held and
// answers no off-board nodes: the render is advisory, and the gate reads the
// node itself at the click.
func (s *StationService) curtainedNodes() map[curtainKey]processes.Node {
	s.curtainMu.Lock()
	defer s.curtainMu.Unlock()
	gen := processes.NodeGeneration()
	if s.curtainLoaded && s.curtainedGen == gen {
		return s.curtained
	}
	rows, err := s.db.ListCurtainedProcessNodes()
	if err != nil {
		log.Printf("station view: read curtained nodes: %v", err)
		return nil
	}
	m := make(map[curtainKey]processes.Node, len(rows))
	for _, n := range rows {
		m[curtainKey{n.ProcessID, n.CoreNodeName}] = n
	}
	s.curtained, s.curtainedGen, s.curtainLoaded = m, gen, true
	return m
}

// CellPictureForStation builds one station's cell picture: the fetch the page
// makes when its poll's version stops matching the picture it holds; the poll
// carries the version alone, since the picture costs two queries and a deep
// copy of the plant's NGRP map and changes only when a cell is edited. The
// running style's claims and the process's back positions come from one claims
// read. A failed read draws less of the picture, never none. No such station
// is (nil, nil), which the door answers 404 (the store's sql.ErrNoRows is
// not passed up as an error).
// PIN: TestOperatorStations_CellPicture_NoSuchStationIs404
func (s *StationService) CellPictureForStation(stationID int64) (*domain.CellPicture, error) {
	station, err := s.db.GetLiveOperatorStation(stationID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	process, err := s.db.GetProcess(station.ProcessID)
	if err != nil {
		return nil, err
	}
	live := s.liveClaims(process.ID)
	active := map[string]domain.NodeClaim{}
	if process.ActiveStyleID != nil {
		for _, c := range live {
			if c.StyleID == *process.ActiveStyleID {
				active[c.CoreNodeName] = c
			}
		}
	}
	// The board's picture draws what the running flow uses, the composer's
	// what the cell may use; neither needs coordinates (the route strip is
	// drawn from the claim's names).
	return s.cellPicture(stationID, process, active, live, nil, cellPictureOptions{}), nil
}

// cellPictureOptions is what differs between the two pictures of one cell;
// the positions, the claims and the join rule are one builder, so an operator
// and an engineer never see two different cells.
type cellPictureOptions struct {
	// stagingOffers is the process's enabled staging-role routing nodes, on the
	// composer's picture and not the board's.
	stagingOffers []string
}

// cellPicture is the builder both scopes go through: the station's fetch above
// and the desktop composer's process-wide read (processCellPicture). nodes is
// the process's node list when the caller already has it (the desktop read
// does), and nil to read it here.
func (s *StationService) cellPicture(stationID int64, process *processes.Process,
	active map[string]domain.NodeClaim, live []processes.NodeClaim, nodes []processes.Node,
	opts cellPictureOptions) *domain.CellPicture {

	if nodes == nil {
		var err error
		nodes, err = s.db.ListProcessPositionsByProcess(process.ID)
		if err != nil {
			log.Printf("cell picture: list process nodes for %d: %v", process.ID, err)
		}
	}
	in := domain.CellPictureInput{
		StationID: stationID, Nodes: nodes, Claims: active,
		// DERIVED, NOT QUERIED. The removed store.ListBackPositionNames read the same rows
		// this caller already has, with its own JOIN. See
		// domain.BackPositionNames.
		BackPositions: domain.BackPositionNames(live),
		StagingOffers: opts.stagingOffers,
	}
	var activeStyleID int64
	if process.ActiveStyleID != nil {
		activeStyleID = *process.ActiveStyleID
	}
	if s.sceneGeometry != nil {
		in.Geometry = s.sceneGeometry()
	}
	if s.coreNodeGroups != nil {
		in.Groups = s.coreNodeGroups()
	}
	// THE PICTURE CARRIES ITS OWN VERSION, built from the same facts the poll
	// builds it from — so a picture assembled from rows NEWER than the version
	// that sent the page here comes back stamped with the newer one, and the
	// next poll matches instead of asking again.
	in.Version = domain.CellPictureVersion(domain.CellPictureVersionInput{
		StationID: stationID, ProcessID: process.ID, ActiveStyleID: activeStyleID,
		NodeGeneration: processes.NodeGeneration(), PlantGeneration: s.plantGen(),
		Claims: live,
	})
	return domain.BuildCellPicture(in)
}

// liveClaims is every live claim of a process as one flat list — the shape the
// picture's two derivations want. liveClaimsByStyle's map is the picker's.
func (s *StationService) liveClaims(processID int64) []processes.NodeClaim {
	rows, err := processes.ListLiveClaimsByProcess(s.db.DB, processID)
	if err != nil {
		log.Printf("cell picture: list live claims for process %d: %v", processID, err)
		return nil
	}
	return rows
}

// ── Per-station CRUD ────────────────────────────────────────────────

// List returns every operator_stations row.
func (s *StationService) List() ([]stations.Station, error) {
	return s.db.ListOperatorStations()
}

// ListByProcess returns operator_stations rows for one process.
func (s *StationService) ListByProcess(processID int64) ([]stations.Station, error) {
	return s.db.ListOperatorStationsByProcess(processID)
}

// Get returns one operator_station by id; a deleted screen (a tombstone, Edge
// v64) is sql.ErrNoRows, as its row's absence answered before.
func (s *StationService) Get(id int64) (*stations.Station, error) {
	return s.db.GetLiveOperatorStation(id)
}

// Create inserts a station, generating code and sequence when not
// supplied.
func (s *StationService) Create(in stations.Input) (int64, error) {
	return s.db.CreateOperatorStation(in)
}

// Update modifies an operator_station.
func (s *StationService) Update(id int64, in stations.Input) error {
	return s.db.UpdateOperatorStation(id, in)
}

// Delete removes an operator_station.
func (s *StationService) Delete(id int64) error {
	return s.db.DeleteOperatorStation(id)
}

// Touch updates last_seen_at and health_status, on each connect and heartbeat
// of a station's event stream (the www router's station toucher). Throttled
// (touchThrottle), since it is a write on the Edge's one connection and queues
// ahead of the boards' reads, for a column nothing behaves on: a repeated
// same-status refresh inside the window is dropped, and a status change writes
// through.
// PIN: TestTouch_ThrottlesRepeatedSameStatus, TestTouch_StatusChangeWritesThrough
func (s *StationService) Touch(id int64, healthStatus string) error {
	s.touchMu.Lock()
	if s.touched == nil {
		s.touched = make(map[int64]touchState)
	}
	prev, seen := s.touched[id]
	if seen && prev.status == healthStatus && time.Since(prev.at) < touchThrottle {
		s.touchMu.Unlock()
		return nil
	}
	// Record before the write so a slow or failing write cannot turn into a
	// tight retry loop on the hot path.
	s.touched[id] = touchState{status: healthStatus, at: time.Now()}
	s.touchMu.Unlock()
	return s.db.TouchOperatorStation(id, healthStatus)
}

// Move swaps the sequence of a station with its neighbour in the
// given direction ("up" or "down").
func (s *StationService) Move(id int64, direction string) error {
	return s.db.MoveOperatorStation(id, direction)
}

// GetNodeNames returns the core_node_name list for a station.
func (s *StationService) GetNodeNames(stationID int64) ([]string, error) {
	return s.db.GetStationNodeNames(stationID)
}

// newStationView loads the station and its process and fills the board header:
// the current and target styles, the style list, and the active changeover with
// this station's task on it. The style and changeover reads are best-effort --
// a board that renders without a style chip beats no board. last is the
// process's open changeover, else its last one, for the tiles
// (prefetchBoardData); nil for none, or when it cannot be read.
func (s *StationService) newStationView(stationID int64) (view *store.OperatorStationView, last *processes.Changeover, err error) {
	station, err := s.db.GetLiveOperatorStation(stationID)
	if err != nil {
		return nil, nil, err
	}
	process, err := s.db.GetProcess(station.ProcessID)
	if err != nil {
		return nil, nil, err
	}

	view = &store.OperatorStationView{
		Station: *station,
		Process: *process,
	}
	if process.ActiveStyleID != nil {
		if st, err := s.db.GetStyle(*process.ActiveStyleID); err == nil {
			view.CurrentStyle = st
		}
	}
	if process.TargetStyleID != nil {
		if st, err := s.db.GetStyle(*process.TargetStyleID); err == nil {
			view.TargetStyle = st
		}
	}
	view.AvailableStyles, _ = s.db.ListStylesByProcess(process.ID)
	// The picker's shape, not the composer's: the board polls this, and the
	// composer's rest is fetched when it opens (GET
	// /api/operator-stations/{id}/composer). The styles are passed in.
	claimsByStyle := s.liveClaimsByStyle(process.ID)
	// nil for the node list: the picker scope never reads it, and a closure
	// that could would put a node-list query back on the poll.
	view.Composer = s.buildComposerData(process.ID, view.AvailableStyles, claimsByStyle, composerPicker, nil)
	// The cell picture's version, not the picture (CellPictureForStation),
	// from inputs in hand: the picker's claims, flattened, and two in-memory
	// generations. No new statement.
	// PIN: TestStationView_CarriesAVersionAndNoPicture
	var activeStyleID int64
	if process.ActiveStyleID != nil {
		activeStyleID = *process.ActiveStyleID
	}
	flat := make([]processes.NodeClaim, 0, 32)
	for _, rows := range claimsByStyle {
		flat = append(flat, rows...)
	}
	view.CellVersion = domain.CellPictureVersion(domain.CellPictureVersionInput{
		StationID: stationID, ProcessID: process.ID, ActiveStyleID: activeStyleID,
		NodeGeneration: processes.NodeGeneration(), PlantGeneration: s.plantGen(),
		Claims: flat,
	})
	last, _ = s.db.LatestProcessChangeover(process.ID)
	if last != nil && !last.State.IsTerminal() {
		view.ActiveChangeover = last
	}
	return view, last, nil
}

// boardData is everything the tile loop needs, read once for the whole board
// rather than per tile: one read per board, never per tile, since every read
// queues on the Edge's one connection.
type boardData struct {
	activeClaims        map[string]processes.NodeClaim
	targetClaims        map[string]processes.NodeClaim
	pressPositionClaims map[int64]*processes.NodeClaim
	runtimes            map[int64]*processes.RuntimeState
	boardOrders         map[int64][]orders.Order
	refusals            map[string]map[string]domain.SupplyRefusal
	byPayload           map[string]domain.CellSupplyRefusal
	activeBuckets       map[int64][]lineside.Bucket
	strandedBuckets     map[int64][]lineside.Bucket
	// outsides is, per tile that is a fed produce press, its outside
	// position's process node (SEND BACK's orders are created there). The
	// board-wide order read covers them.
	outsides map[int64]processes.Node
	// changeover is the process's active changeover, the view's own
	// (newStationView's read), nil when none: SEND BACK's "a changeover is
	// armed", as its route asks it.
	changeover *processes.Changeover
	// changeoverLegs are the orders its tasks name (changeoverLegs): the
	// release offers' changeover fact.
	changeoverLegs map[int64]bool
	// old is the board's orders that changeover, or the last one, is still
	// clearing (oldOrders).
	old map[int64]string
	// startRefused is the sentence of a START Core refused, by the process
	// nodes it would have changed (domain.Changeover.StartRefused).
	startRefused map[int64]string
	// storedBefore holds the steps of each board order stored before
	// per-release facts (storedBeforeSteps), for its offer.
	storedBefore map[int64]string
}

// prefetchBoardData performs every board-wide read the tile loop depends on.
// Each is fail-open on its own terms: a failed enrichment renders a board
// missing that detail, never no board. last is the process's open changeover,
// else its last (newStationView).
func (s *StationService) prefetchBoardData(
	process *processes.Process, nodes []processes.Node, nodeTaskMap map[int64]processes.NodeTask,
	last *processes.Changeover,
) *boardData {
	changeover := last
	if last != nil && last.State.IsTerminal() {
		changeover = nil
	}
	// One query each for the whole board. Claims index by core node name
	// (claimsByCoreNode); a failed read leaves a nil map, and the tile reads
	// "no claim".
	var activeClaims, targetClaims map[string]processes.NodeClaim
	if process.ActiveStyleID != nil {
		activeClaims, _ = claimsByCoreNode(s.db.DB, *process.ActiveStyleID)
	}
	if process.TargetStyleID != nil {
		targetClaims, _ = claimsByCoreNode(s.db.DB, *process.TargetStyleID)
	}
	// Press-index fan-out claims, once for the board; free on a board with no
	// active changeover.
	pressPositionClaims := pressPositionClaimsForBoard(s.db.DB, nodes, nodeTaskMap, activeClaims, targetClaims)
	nodeIDs := make([]int64, 0, len(nodes))
	nodeKeys := make([]orders.NodeKey, 0, len(nodes))
	for _, node := range nodes {
		nodeIDs = append(nodeIDs, node.ID)
		nodeKeys = append(nodeKeys, orders.NodeKey{ProcessNodeID: node.ID, CoreNodeName: node.CoreNodeName})
	}
	// SEND BACK's orders live on each fed produce press's outside position;
	// the board-wide order read widens to those nodes (sendBackOutsides), at
	// no statement of its own.
	outsides := s.sendBackOutsides(nodes, activeClaims)
	for _, on := range outsides {
		nodeKeys = append(nodeKeys, orders.NodeKey{ProcessNodeID: on.ID, CoreNodeName: on.CoreNodeName})
	}
	// Runtime rows, one SELECT for the board: the read half of
	// EnsureProcessNodeRuntime. The tile loop still ensures a node missing
	// here, so the insert happens for the same nodes.
	runtimes, err := processes.RuntimesForNodes(s.db.DB, nodeIDs)
	if err != nil {
		runtimes = nil // fall back to per-node Ensure below
	}
	boardOrders, err := orders.ListActiveByNodeKeys(s.db.DB, nodeKeys)
	if err != nil {
		boardOrders = nil
	}
	var storedBefore map[int64]string
	var live []orders.Order
	for _, legs := range boardOrders {
		live = append(live, legs...)
		for id, raw := range storedBeforeSteps(s.db.DB, legs) {
			if storedBefore == nil {
				storedBefore = map[int64]string{}
			}
			storedBefore[id] = raw
		}
	}
	// A read that fails offers what the rows say; the doors read it again and
	// refuse (release G4).
	old, err := s.oldOrders(last, live)
	if err != nil {
		log.Printf("station view: process %d: read what its changeover still clears: %v", process.ID, err)
	}
	// Standing supply refusals, one read for the board, indexed loader node,
	// payload, refusal: the table holds only what is open, so the whole-table
	// read is cheaper than one per card. A failed read draws no refusals.
	refusals := map[string]map[string]domain.SupplyRefusal{}
	// byPayload is the customer's index of the same rows: a cell does not know
	// which window supplies it, so it looks up by part, and the sentence names
	// the window that said it.
	byPayload := map[string]domain.CellSupplyRefusal{}
	if open, rerr := s.db.ListOpenSupplyRefusals(); rerr == nil {
		for _, r := range open {
			if refusals[r.LoaderNode] == nil {
				refusals[r.LoaderNode] = map[string]domain.SupplyRefusal{}
			}
			refusals[r.LoaderNode][r.PayloadCode] = domain.SupplyRefusal{
				RefusedAt: r.RefusedAt,
				RefusedBy: r.RefusedBy,
				Answered:  r.Answered(),
				AckChoice: r.AckChoice,
			}
			// An unanswered refusal wins over an answered one for the part:
			// it still needs a person, and the modal fires on it.
			if prev, seen := byPayload[r.PayloadCode]; seen && !prev.Answered {
				continue
			}
			byPayload[r.PayloadCode] = domain.CellSupplyRefusal{
				LoaderNode: r.LoaderNode, PayloadCode: r.PayloadCode,
				RefusedAt: r.RefusedAt, RefusedBy: r.RefusedBy,
				Answered: r.Answered(), AckChoice: r.AckChoice,
			}
		}
	}
	activeBuckets, err := lineside.ListActiveForNodes(s.db.DB, nodeIDs)
	if err != nil {
		activeBuckets = nil // best-effort, as the per-node call was
	}
	strandedBuckets, err := lineside.ListStrandedForNodes(s.db.DB, nodeIDs)
	if err != nil {
		strandedBuckets = nil
	}
	return &boardData{
		activeClaims:        activeClaims,
		targetClaims:        targetClaims,
		pressPositionClaims: pressPositionClaims,
		runtimes:            runtimes,
		boardOrders:         boardOrders,
		refusals:            refusals,
		byPayload:           byPayload,
		activeBuckets:       activeBuckets,
		strandedBuckets:     strandedBuckets,
		outsides:            outsides,
		changeover:          changeover,
		changeoverLegs:      changeoverLegs(nodeTaskMap),
		old:                 old,
		startRefused:        s.startRefusedAt(last),
		storedBefore:        storedBefore,
	}
}

// startRefusedAt is, by process node, the sentence of the START last, the
// process's latest changeover, was before Core refused it: at each node it
// would have changed, read off its tasks. Nil, and no read, unless one was
// refused in the last minutes (domain.Changeover.StartRefused).
// PIN: TestChangeoverStart_ARefusedStartIsSaidOnTheTiles
func (s *StationService) startRefusedAt(last *processes.Changeover) map[int64]string {
	why := last.StartRefused(clock.Now())
	if why == "" {
		return nil
	}
	tasks, err := s.db.ListChangeoverNodeTasks(last.ID)
	if err != nil {
		log.Printf("station view: changeover %d: read the positions of a refused START: %v", last.ID, err)
	}
	out := map[int64]string{}
	for _, t := range tasks {
		if t.Situation != string(domain.SituationUnchanged) {
			out[t.ProcessNodeID] = why
		}
	}
	return out
}

// adoptChangeoverParticipants returns the tiles this station's board shows,
// which is NOT simply the nodes assigned to it: a press-index extension position is
// auto-created with no operator_station_id, so it belongs on the board of the
// press it extends. It also returns the per-node task map and, for an adopted
// position, the name of the node it hangs under.
func (s *StationService) adoptChangeoverParticipants(
	stationID int64, changeover *processes.Changeover,
) ([]processes.Node, map[int64]processes.NodeTask, map[int64]string, error) {
	nodes, err := s.db.ListProcessNodesByStation(stationID)
	if err != nil {
		return nil, nil, nil, err
	}
	nodeTaskMap := map[int64]processes.NodeTask{}
	childOf := map[int64]string{}

	// A press-index extension position has no station, so: the gate is the
	// changeover, not a station task row; the tasks are read unfiltered,
	// keyed by node; each participant's station is resolved (own, then its
	// owning task's node) and those belonging here join as child tiles.
	// PIN: TestBuildView_TaskAttachesWithoutAStationTaskRow, TestBuildView_StationlessPositionRendersAsChildTile
	if changeover != nil {
		allTasks, _ := s.db.ListChangeoverNodeTasks(changeover.ID)
		taskByID := make(map[int64]processes.NodeTask, len(allTasks))
		for _, nodeTask := range allTasks {
			nodeTaskMap[nodeTask.ProcessNodeID] = nodeTask
			taskByID[nodeTask.ID] = nodeTask
		}

		known := make(map[int64]bool, len(nodes))
		for i := range nodes {
			known[nodes[i].ID] = true
		}
		// Is this changeover run from this board? From the station's own
		// nodes, before any adoption: the anchor of the orphan fallback.
		stationRunsChangeover := false
		for i := range nodes {
			if _, ok := nodeTaskMap[nodes[i].ID]; ok {
				stationRunsChangeover = true
				break
			}
		}
		parts, perr := s.db.ListParticipantsWithStation(changeover.ID)
		if perr != nil {
			log.Printf("station view: resolve participant stations for changeover %d: %v", changeover.ID, perr)
		}
		for _, p := range parts {
			if p.ProcessNodeID == nil || known[*p.ProcessNodeID] {
				continue
			}
			// Owner: no station, its owning task's station is this one.
			// Orphan: a fanned-out position owning its task resolves to no
			// station and joins the board running the changeover. Only while
			// it is active: an on-deck position is never a permanent tile.
			// PIN: TestBuildView_FannedOutPositionStillRenders, TestBuildView_StationlessPositionStaysOffUnrelatedBoards
			byOwner := p.StationID != nil && *p.StationID == stationID && p.StationSource == "owner"
			orphan := p.StationID == nil && stationRunsChangeover
			if !byOwner && !orphan {
				continue
			}
			child, gerr := s.db.GetProcessNode(*p.ProcessNodeID)
			if gerr != nil || child == nil {
				continue
			}
			// A child of the node whose task owns it, never of itself: a
			// fanned-out position stands as its own tile.
			if p.OwningTaskID != nil {
				if owner, ok := taskByID[*p.OwningTaskID]; ok && owner.ProcessNodeID != child.ID {
					childOf[child.ID] = owner.NodeName
				}
			}
			nodes = append(nodes, *child)
			known[child.ID] = true
		}
	}
	return nodes, nodeTaskMap, childOf, nil
}

// tileClaim is the claim a tile holds (StationNodeView.ActiveClaim), which its
// swap_ready and other claim-keyed gates read: a Core loader's, else the active
// style's, else a fanned-out press position's.
func tileClaim(f OfferClaimFacts) *processes.NodeClaim {
	return cmp.Or(f.Loader, f.Active, f.Position)
}

// NodeSwapReady is a tile's swap_ready for one node, for a reader with no
// board (the sim operator): store.ComputeSwapReady against the tile's claim
// and the node's task in its process's active changeover, read as BuildView
// reads them (buildNodeTile), and false where an order at the node is being
// ended, as the tile. A row it cannot read is an error.
//
// PIN: TestNodeSwapReady_AnswersAsTheTile, TestChangeoverStart_NoReleaseWhileCoreActs
func (s *StationService) NodeSwapReady(nodeID int64) (bool, error) {
	node, err := s.db.GetProcessNode(nodeID)
	if err != nil {
		return false, fmt.Errorf("node %d: %w", nodeID, err)
	}
	process, err := s.db.GetProcess(node.ProcessID)
	if err != nil {
		return false, fmt.Errorf("node %d: read its process: %w", nodeID, err)
	}
	// As the tile: a node with no runtime row yet gets one (buildNodeTile).
	runtime, err := s.db.EnsureProcessNodeRuntime(nodeID)
	if err != nil {
		return false, fmt.Errorf("node %d: read its runtime: %w", nodeID, err)
	}
	var task *processes.NodeTask
	co, err := s.db.LatestProcessChangeover(process.ID)
	if err != nil {
		return false, fmt.Errorf("node %d: read its process's changeover: %w", nodeID, err)
	}
	rows := ReleaseOfferRows{NodeID: nodeID}
	if rows.Legs, err = s.db.ListActiveOrdersByProcessNode(nodeID); err != nil {
		return false, fmt.Errorf("node %d: read its orders: %w", nodeID, err)
	}
	if rows.Old, err = s.oldOrders(co, rows.Legs); err != nil {
		return false, fmt.Errorf("node %d: read what its changeover still clears: %w", nodeID, err)
	}
	if co != nil && !co.State.IsTerminal() {
		task, err = s.db.GetChangeoverNodeTaskByNode(co.ID, nodeID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return false, fmt.Errorf("node %d: read its changeover task: %w", nodeID, err)
		}
	}
	if rows.Cancelling = co.CancellingAt(task); !rows.presses() {
		return false, nil // as the tile: its doors refuse a tap (release G10)
	}
	return store.ComputeSwapReady(s.db, s.nodeTileClaim(node, process, task), runtime, task), nil
}

// nodeTileClaim reads tileClaim's facts for one node as the board's prefetch
// does: a press position's claim only where neither the active style nor the
// target style claims the node (pressPositionClaimsForBoard).
func (s *StationService) nodeTileClaim(node *processes.Node, process *processes.Process, task *processes.NodeTask) *processes.NodeClaim {
	f := OfferClaimFacts{Loader: s.loaderClaim(node.CoreNodeName)}
	if node.CoreNodeName == "" {
		return tileClaim(f)
	}
	var target *processes.NodeClaim
	if process.ActiveStyleID != nil {
		f.Active, _ = s.db.GetStyleNodeClaimByNode(*process.ActiveStyleID, node.CoreNodeName)
	}
	if process.TargetStyleID != nil {
		target, _ = s.db.GetStyleNodeClaimByNode(*process.TargetStyleID, node.CoreNodeName)
	}
	if f.Active == nil && target == nil && task != nil {
		f.Position = pressPositionClaim(*task, node.CoreNodeName, func(id int64) *processes.NodeClaim {
			parent, _ := s.db.GetStyleNodeClaim(id)
			return parent
		})
	}
	return tileClaim(f)
}

// askedOfCore draws what this station has asked of Core and not had taken or
// answered: a line's request (CoreWait) and an unloader window's ask
// (AskPending), each by the engine's own reading.
func (s *StationService) askedOfCore(nv *store.StationNodeView, node processes.Node) {
	if s.coreWait != nil {
		nv.CoreWait = s.coreWait(nv.ActiveClaim, node.ID, nv.Orders, nv.ChangeoverTask)
	}
	for i := range nv.Orders {
		o := &nv.Orders[i]
		o.Elsewhere = s.worksLine != nil && nv.ActiveClaim != nil && !o.Departed && !s.worksLine(o, nv.ActiveClaim)
	}
	if s.unloaderAsk != nil {
		nv.AskPending = s.unloaderAsk(node.CoreNodeName)
	}
}

// keepStagedTile draws the keep-staged keeper's word on a line's tile: its
// reason, how it stands (domain.KeepStagedChip), and whether the panel offers
// its restart (a hold a person may end); and the bin a person must move off the
// line's spot (domain.BlockedSpot), in place of the keeper's word where that is
// what it says.
func (s *StationService) keepStagedTile(nv *store.StationNodeView, coreNode string, switchOnBoard bool) {
	var w domain.KeepStagedWord
	if s.keepStaged != nil {
		w = s.keepStaged(coreNode)
	}
	nv.SpotBlocked = domain.BlockedSpot(w, nv.Orders)
	if domain.BlockedSpot(w, nil) != nil {
		return
	}
	nv.KeepStagedNote = w.Note
	nv.KeepStagedChip = domain.KeepStagedChip(w, switchOnBoard)
	nv.KeepStagedRestart = domain.KeeperHeld{Hold: w.Hold, Sentence: w.Note}.Restartable()
}

// autoReorderTile draws a held automatic ask on a position's tile: the sweep's
// own decider (domain.AutoReorderHeld) on the claim, row and line switch in
// hand, on the engine's clock, which stamped the hold; its reason and reorder
// point for the panel, how it stands, and whether the panel offers its restart.
// The line's switch puts no word on the tile where the header carries it
// (KeeperChip); the panel still says it.
// PIN: TestBuildView_AHeldTileCarriesItsChip
func autoReorderTile(nv *store.StationNodeView, process *processes.Process, runtime *processes.RuntimeState) {
	held := domain.AutoReorderHeld(nv.ActiveClaim, process.AutoReorderOff(), runtime, clock.Now())
	if !held.Holds() {
		return
	}
	nv.AutoReorderHold = held.Hold
	nv.AutoReorderNote = held.Sentence + " " + domain.ReorderPointNote(nv.ActiveClaim)
	nv.AutoReorderChip = domain.KeeperChip(held.Hold, process.AutoReorderSwitchHMI)
	nv.AutoReorderRestart = held.Restartable()
}

// buildNodeTile assembles one tile: its claims, runtime, orders, swap-readiness,
// lineside buckets, release error, stranded chip, refusals, and -- for a
// loader window or position -- the loader as the board reads it.
//
// Every board-wide read it needs is already on b; it issues no query of its
// own, which is what the prefetch exists for.
func (s *StationService) buildNodeTile(
	node processes.Node, process *processes.Process, b *boardData,
	childOf map[int64]string, nodeTaskMap map[int64]processes.NodeTask,
) store.StationNodeView {
	nodeView := store.StationNodeView{Node: node}
	runtime := b.runtimes[node.ID]
	if runtime == nil {
		// No row yet (a fresh node), or the batch read failed: Ensure
		// makes it.
		runtime, _ = s.db.EnsureProcessNodeRuntime(node.ID)
	}
	runtime = s.asPressed(runtime)
	nodeView.Runtime = runtime
	// Core's loader first: a Core loader's window or position reads as the
	// loader's synthesized claim whatever stored claim sits there, through
	// the resolver the engine uses, and carries the loader's facts (Loader).
	// A node no loader names takes its stored active claim.
	// PIN: TestLoaderPrecedence_CoreLoaderWinsOverAStoredClaim
	var claims OfferClaimFacts
	if s.loaders != nil && node.CoreNodeName != "" {
		if l, lerr := s.loaders.LoaderForNode(domain.NodeID(node.CoreNodeName)); lerr == nil && l != nil {
			claims.Loader = l.SynthClaim(domain.NodeID(node.CoreNodeName))
			nodeView.Loader = s.tileLoader(l, node.CoreNodeName)
		}
	}
	if process.ActiveStyleID != nil && node.CoreNodeName != "" {
		if c, ok := b.activeClaims[node.CoreNodeName]; ok {
			claims.Active = &c
		}
	}
	if process.TargetStyleID != nil && node.CoreNodeName != "" {
		if c, ok := b.targetClaims[node.CoreNodeName]; ok {
			claim := c
			nodeView.TargetClaim = &claim
		}
	}
	// A fanned-out press position owns work but no claim row: it takes the
	// claim the planner built (pressPositionClaimsForBoard), or every
	// claim-keyed gate on the tile fails closed.
	// PIN: TestBuildView_FannedOutPositionGetsSynthesizedClaim
	claims.Position = b.pressPositionClaims[node.ID]
	nodeView.ActiveClaim = tileClaim(claims)
	if nodeTask, ok := nodeTaskMap[node.ID]; ok {
		taskCopy := nodeTask
		nodeView.ChangeoverTask = &taskCopy
		nodeView.ChangeoverDone = taskCopy.State.IsTerminal(taskCopy.Situation)
	}
	// A child tile is here because the node it extends is: it owns no task
	// and no order, so the board draws no release button.
	nodeView.ChildOfNode = childOf[node.ID]
	// The tile's orders include those sourcing from its core node: a
	// loader's orders are tracked at the line node, and the loader's
	// operator needs to see the demand (orders.ListActiveByNodeKeys).
	// Scar: service-loader-tile-shows-sourced-orders
	nodeView.Orders = b.boardOrders[node.ID]
	nodeView.SwapReady = store.ComputeSwapReady(s.db, nodeView.ActiveClaim, runtime, nodeView.ChangeoverTask)
	nodeView.ReleasesAsPair = store.ReleasesAsPair(nodeView.ActiveClaim)
	// Lineside piles, for the modal's active bar and count-anomaly chip;
	// none means nothing pulled to the bench yet.
	nodeView.LinesideActive = b.activeBuckets[node.ID]
	nodeView.LinesideStranded = b.strandedBuckets[node.ID]
	// The chip and the buttons: from the node's live orders, which the
	// board's prefetch already holds (release_render.go).
	nodeView.ReleasePress = releasePress(nodeView.Orders)
	// What each button offers is decided against the claims the door reads,
	// from the rows in hand (OfferClaimsAt).
	if b.changeover != nil {
		claims.To = nodeView.TargetClaim
	}
	s.pointerClaim(&claims, runtime)
	task := nodeView.ChangeoverTask
	rows := ReleaseOfferRows{
		NodeID: node.ID, CoreNode: node.CoreNodeName, Seat: s.SeatOfferFacts(node.CoreNodeName, claims, runtime),
		Legs: nodeView.Orders, Changeover: b.changeoverLegs, Steps: b.storedBefore,
		TaskChanges: task != nil && task.Situation != string(domain.SituationUnchanged),
		Old:         b.old,
		Cancelling:  b.changeover.CancellingAt(task),
	}
	// The RELEASE button's word is the fact its screen opens on.
	nodeView.ReleaseShort = rows.Seat.Short
	nodeView.ReleasePurposes, nodeView.ReleaseOffers = ReleaseOffers(rows, releasePurposes(nodeView.Orders))
	if !rows.presses() {
		// Its doors refuse a tap here (release G10): no pair RELEASE, and the
		// card says why on a staged leg's.
		nodeView.SwapReady = false
		nodeView.ReleaseRefused = rows.positionRefusal()
	}
	nodeView.StartRefused = b.startRefused[node.ID]
	s.keepStagedTile(&nodeView, node.CoreNodeName, process.AutoReorderSwitchHMI)
	s.askedOfCore(&nodeView, node)
	nodeView.CountWaits = countWaits(node.CoreNodeName, nodeView.ActiveClaim, runtime)
	autoReorderTile(&nodeView, process, runtime)
	// The customer's half: this node has a live order for a part a loader
	// has refused. The supplier is not its own customer: a window's own
	// orders are the calls it was asked to fill, so its own refusal (keyed
	// by core node name, as the refusal stores it) is skipped.
	// Scar: service-supplier-not-its-own-customer
	if len(b.byPayload) > 0 {
		for i := range nodeView.Orders {
			o := nodeView.Orders[i]
			if o.PayloadCode == "" || protocol.IsTerminal(o.Status) {
				continue
			}
			r, ok := b.byPayload[o.PayloadCode]
			if !ok || r.LoaderNode == node.CoreNodeName {
				continue
			}
			rc := r
			nodeView.SupplyRefusedForMe = &rc
			break
		}
	}
	applyLoaderRefusals(&nodeView, node, b)
	nodeView.SendBackFacts = sendBackFacts(node, nodeView.ActiveClaim, runtime, b)
	return nodeView
}

// applyLoaderRefusals adds a loader window's standing refusals, from the one
// snapshot taken for the board. Role-agnostic on purpose: an unloader states
// the same kind of thing about empties that a loader states about parts, and
// only the WORDING differs, which lives on the render side.
func applyLoaderRefusals(nodeView *store.StationNodeView, node processes.Node, b *boardData) {
	if !nodeView.ActiveClaim.IsLoaderNode() {
		return
	}
	if forThisWindow := b.refusals[node.CoreNodeName]; len(forThisWindow) > 0 {
		nodeView.SupplyRefusals = forThisWindow
	}
}

// tileLoader is the board's reading of the Core loader at a node: what the
// station's JSON carries in place of the synthesised claim. Resolved by node,
// not by a claim's role, through the SAME resolver the runtime uses, so the
// board and the engine never disagree about which loader a window belongs to.
//
// Parts are scoped to THIS node, the same per-node set the load and request
// gates use: a dedicated home shows only its own pinned part, a buffer none.
func (s *StationService) tileLoader(l *domain.Loader, coreNode string) *domain.TileLoader {
	codes := l.LoadablePayloadCodesAt(domain.NodeID(coreNode))
	parts := make([]domain.TileLoaderPart, 0, len(codes))
	for _, c := range codes {
		parts = append(parts, domain.TileLoaderPart{Code: c})
	}
	tl := &domain.TileLoader{
		Role:               string(l.Role()),
		Layout:             string(l.Layout()),
		Replenishment:      string(l.Replenishment()),
		OutboundDest:       l.OutboundDest(),
		Parts:              parts,
		LeavesBare:         l.LeavesBare(),
		TakesBare:          l.TakesBare(),
		PulledDirectly:     l.PulledDirectly(),
		BoardShowsAllParts: l.BoardShowsAllParts(),
		NoClearPartials:    l.NoClearPartials(),
		DwellMinutes:       l.DwellMinutes(),
	}
	if l.ActsAsUnloader() && s.carrierCatalog != nil {
		tl.Carriers = carriersFor(s.carrierCatalog(), codes)
	}
	return tl
}

// carriersFor is the bin types an unloader's CLEAR panels offer for a node's
// parts: the catalog's types for those parts, in catalog order, each once;
// every type in the catalog when the parts match none (or there are no parts),
// so an operator is never left in front of an empty menu on a node nobody has
// finished configuring.
// PIN: TestCarriersFor
func carriersFor(catalog []protocol.PayloadBinTypeInfo, parts []string) []string {
	pick := func(match func(protocol.PayloadBinTypeInfo) bool) []string {
		var out []string
		seen := map[string]bool{}
		for _, e := range catalog {
			if !seen[e.BinTypeCode] && match(e) {
				seen[e.BinTypeCode] = true
				out = append(out, e.BinTypeCode)
			}
		}
		return out
	}
	out := pick(func(e protocol.PayloadBinTypeInfo) bool {
		return len(parts) == 0 || slices.Contains(parts, e.PayloadCode)
	})
	if len(out) == 0 {
		out = pick(func(protocol.PayloadBinTypeInfo) bool { return true })
	}
	return out
}

// countWaits is the board's sentence for a sequential position the line has
// moved onto before its bin arrived: a RELEASE on the other side moves the
// line here, and while no bin is bound the tick path holds the count in
// pending_uop_delta for the bin's bind. From the claim and runtime in hand: no
// read.
func countWaits(coreNode string, claim *processes.NodeClaim, rt *processes.RuntimeState) string {
	if claim.ABPartner() == "" {
		return ""
	}
	if rt == nil || !rt.ActivePull || rt.ActiveBinID != nil {
		return ""
	}
	return fmt.Sprintf("The line is on %s and no bin has landed.", coreNode)
}
