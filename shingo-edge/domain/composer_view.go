package domain

// ComposerData is what the Flow Composer reads, and nothing else: the picker's
// rows, the set-up card's parts, the position panel's option lists and the
// waypoints the "Robot drives via" row offers, so a field the composer stops
// reading is one to delete. The station view carries the picker's shape alone
// (Styles and RecentTargets), so the poll waits on nothing; every field past it
// is a composer read's own, made on a tap and held for the session. Which read
// carries which field is service's composerScope.
type ComposerData struct {
	// Styles is the picker's rows and the set-up card's contents: every live
	// style of this process with what the operator needs to choose between
	// them. AvailableStyles carries the same styles as bare names; this adds
	// the flow summary, the parts and the verdict.
	Styles []ComposerStyle `json:"styles"`
	// RecentTargets is the picker's RECENT group — the last distinct styles
	// this process changed over TO, newest first, at most four.
	RecentTargets []int64 `json:"recent_targets,omitempty"`
	// Routing is the enabled routing set: the sources, staging slots and
	// destinations the desktop's position panel may offer. Disabled rows are
	// filtered here rather than in the JS: a retired lane is not an option the
	// operator should have to know not to pick. The desktop read's alone.
	Routing []ComposerRoutingNode `json:"routing,omitempty"`
	// RoutingOff is the rows of each role the process has and has not switched
	// on, role name to node names; absent when every row is enabled. A role
	// with no enabled rows would otherwise draw a heading over nothing, which
	// reads as a broken derivation; the names say which nodes wait and so
	// whether the roles are right, where a count could not. They are names,
	// not rows: a disabled row is a decision somebody has not made, and the
	// screens say where to make it rather than let it be made from here. The
	// desktop read's alone.
	RoutingOff map[string][]string `json:"routing_off,omitempty"`
	// RoutingGaps is, keyed by field, the sentence for a field a new row takes
	// from the routing set that the set cannot fill (RoutingGaps). The
	// desktop's alone — a recipe draft draws it beside the row's empty field;
	// absent when the set has a source and a destination.
	RoutingGaps map[string]string `json:"routing_gaps,omitempty"`
	// UOPRatios is each claimed part's UoP ratio, for a part that reads above
	// 1 only (NodeClaim.PiecesPerCycle, which every claim read resolves): the
	// desktop's count settings show the UoP they make as typed
	// (processes-desktop.js placeRatio). Absent when every part is at 1.
	UOPRatios map[string]int `json:"uop_ratios,omitempty"`
	// Presets are this process's flow presets (recipes), newest version of
	// each name: the station's recipe cards and the desktop's recipe list.
	Presets []ComposerPreset `json:"presets,omitempty"`
	// Palette is the part set the desktop's part pickers offer: the process's
	// stored payload rows unioned with what its live claims run
	// (store/processes.ProcessPalette). It is not ComposerStyle.Parts, what one
	// style runs, which feeds the unplaced-part finding: one field for both
	// made a cell with twelve parts and one placed read "11 parts need a
	// position". It is the process's, so no style carries a copy. The desktop
	// read's alone: the station's read turns it into PartRows.
	Palette []string `json:"palette,omitempty"`
	// Cell is the cell itself: positions in their true arrangement with the
	// running style's choreography on them, the staging lanes it parks at and
	// the waypoints between them. On both composer reads, scoped differently:
	// the desktop's is process-wide (every position of the cell), the
	// station's its own screen's. Both carry the staging lanes the routing set
	// offers, which the board's picture does not: the board draws what the
	// flow is, the composer what it could be.
	Cell *CellPicture `json:"cell,omitempty"`
	// PartRows is the station's part list: every part the process may run
	// (ProcessPalette) with the catalog's name and the CATID a one-part style
	// expects, so a scan of either finds it. The station's composer read only,
	// fetched on CHANGEOVER, not on the poll.
	PartRows []ComposerPartRow `json:"part_rows,omitempty"`
	// NewPart is whether the station's part list draws the New part door, the
	// form that asks Core for a part it does not have (POST
	// /api/processes/{id}/parts): HMI setup on, Core's last heartbeat ack
	// naming the part.create ask, and a carrier type to offer. CarrierTypes is
	// those types, sorted: the non-bare types Core sent with the node list,
	// the only ones the door takes. Both the station's composer read only, and
	// absent where the door is not drawn.
	NewPart      bool     `json:"new_part,omitempty"`
	CarrierTypes []string `json:"carrier_types,omitempty"`
	// Map is the plant's drivable network in the shared scene shape: placed
	// points and the shape of every stored segment. The desktop's key-route
	// walk reads it (viaWaypoints, over shared/scene-net.js), and nothing
	// draws it. The desktop read's alone: the station's composer edits no flow
	// and walks no network, and its robot panel takes the map from GET
	// /api/operator-stations/{id}/scene. Nil when the geometry cache is empty,
	// and then the key-route picker says there is no plant map rather than
	// walking an invented one.
	Map *ComposerMap `json:"map,omitempty"`
	// MapSame is true, and Map then left off, when the desktop's read quoted
	// the revision of the map it already holds (GET .../composer?map_rev=) and
	// that is the revision of the map this Edge holds now. The page keeps
	// drawing the one it has. Absent otherwise: on a read that quoted nothing,
	// quoted another revision (Map is this Edge's), or reached an Edge with no
	// map (Map is absent too, and the page says the map has not arrived). Set
	// by LeaveOffHeldMap.
	MapSame bool `json:"map_same,omitempty"`
}

// LeaveOffHeldMap drops Map and sets MapSame when heldRev is Map's revision:
// the page that asked already holds this map. With no Map, or an empty or
// different heldRev, it changes nothing, so an Edge with no map never says
// "same" whatever the page quotes. The revision is Core's
// (SceneGeometry.Revision), the value the heartbeater quotes back so Core can
// leave the geometry off the node-list sync: one revision is one geometry.
// The map is most of the desktop read's bytes
// (TestProcessComposer_AMapThePageHoldsIsNotSentAgain logs both sizes). It is
// dropped after the build, so the comparison is against the revision of the
// very map that would have been sent; the build is a copy of the cache.
func (d *ComposerData) LeaveOffHeldMap(heldRev string) {
	if d == nil || d.Map == nil || heldRev == "" || d.Map.Revision != heldRev {
		return
	}
	d.Map, d.MapSame = nil, true
}

// ComposerMap is the vendor map's geometry in the shared scene shape: the
// desktop composer read's Map, and the robot panel's
// GET /api/operator-stations/{id}/scene answer (service.SceneMap). The two are
// one builder's (service sceneMap), so they carry the same keys.
type ComposerMap struct {
	// Revision is the cache's, so a reader can say which pull it holds.
	Revision string `json:"revision"`
	// Points is instance_name → placement, for every point in the cache. It is
	// the whole map because the route model places a name that is no vertex
	// by its point and snaps it to the nearest vertex (shared/scene-net.js):
	// a subgraph would lose the places it snaps from.
	Points map[string]ComposerMapPoint `json:"points"`
	// Edges is every drivable segment with both endpoints and, on a curved
	// one, its two control handles. Screen space is the page's business;
	// nothing here is projected.
	Edges []ComposerMapEdge `json:"edges"`
}

// ComposerMapPoint is one placed scene point. Class travels because the join
// rule is on it — a position is the GeneralLocation of that name, never the
// ActionPoint half a metre away (LocateCellPosition).
type ComposerMapPoint struct {
	Class string  `json:"class"`
	X     float64 `json:"x"`
	Y     float64 `json:"y"`
}

// ComposerMapEdge is one drivable segment. Handles is absent on a straight
// segment and four numbers on a curved one: all four or none, because three
// coordinates describe no cubic. An endpoint is a name, not a place: its
// readers (the shared scene modules) look it up in Points, which service
// sceneMap fills with every endpoint, so a point on six lanes ships its
// coordinates once. No length either: shared/scene-net.js measures each row
// from its points and handles. PIN: TestComposerMap_AnEdgeCarriesNoCoordinates.
type ComposerMapEdge struct {
	From    string      `json:"from"`
	To      string      `json:"to"`
	Handles *[4]float64 `json:"h,omitempty"`
}

// ComposerStyle is one picker row.
type ComposerStyle struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
	// CATID is the part identity a scan carries, so the picker's search field
	// matches what the gun reads and not only what the style is called.
	CATID string `json:"catid,omitempty"`
	// ClaimCount is zero for a style nobody has set up — the "Build" verdict,
	// and with the gate off the row that reads "Set up from the desktop".
	ClaimCount int `json:"claim_count"`
	// Modes and Nodes build the row's flow summary ("Index Swap · P01/P04").
	// Nodes rides the picker scope only: it is the core node of every claim,
	// which Claims already says on the scopes that carry Claims. Modes, a word
	// or two per style, rides every scope.
	Modes []string `json:"claim_modes,omitempty"`
	Nodes []string `json:"claim_nodes,omitempty"`
	// Parts is the payloads this style runs, with the position each sits on
	// when it has one: the set-up card's chips. The picker scope only, as
	// Nodes: composer-model's styleFacts derives both from Claims where a
	// surface has them (service composerScope says which scope carries what).
	Parts []ComposerPart `json:"parts,omitempty"`
	// Spots is how many payload slots the style fills — one part on one spot,
	// two parts on two, or one part on two (One Part, Two Spots). With Parts
	// it is what the station matches a pick against to offer "Use Saved
	// Recipe". The picker scope only, like Parts.
	Spots int `json:"spots,omitempty"`
	// LastRun is the day this style was last changed over to, already
	// formatted — the row says "ran 08-29" and nothing computes a date in JS.
	LastRun string `json:"last_run,omitempty"`
	// No verdict rides here: Core's sourceability reaches the screen as the
	// view's sourcing_by_style, keyed by style name, and the composer's picker
	// reads it there as the board's does, so there is one copy of a live feed.

	// SavedFrom and SavedOn are the flow's provenance, for the set-up card's
	// dim line: "Flow saved 09-02 from the desktop", or "... from Press 400".
	// A flow is its claims: SavedFrom is their surface (ClaimSourceAdmin reads
	// "the desktop", ClaimSourceHMI the station's called_by) and SavedOn the
	// newest updated_at among them, formatted here like LastRun. Both are
	// empty for a style with no flow, and SavedFrom is empty when the claims
	// disagree about where they came from: half a flow from each surface has
	// no single answer.
	SavedFrom string `json:"saved_from,omitempty"`
	SavedOn   string `json:"saved_on,omitempty"`
	// Claims is the style's stored cells, so the composer can open a flow
	// without a second read. Collapse()d on the way out.
	Claims []FlowCell `json:"claims,omitempty"`
	// Advanced is what the desktop's Advanced modal shows, keyed by position:
	// the columns of each stored claim the picture has no line for
	// (FlowAdvanced). It sits beside the cells, not inside them: a cell is the
	// shape a preset carries and a save sends back, and neither speaks these
	// columns unless an engineer opened the modal, so "what the row holds" and
	// "what the draft says" stay two values (FlowCell.Advanced's nil). The
	// desktop read's alone: the station has no Advanced modal.
	Advanced map[string]FlowAdvanced `json:"advanced,omitempty"`
}

// ComposerPart is one payload of a style, and where it currently sits.
type ComposerPart struct {
	PayloadCode string `json:"payload_code"`
	// Node is the position this part is claimed on, empty when the style
	// carries the part but no position has it — the amber "unplaced" chip.
	Node string `json:"node,omitempty"`
}

// ComposerRoutingNode is one enabled member of the routing set. It carries no
// label: the only label a writer sets is the node's own name. Sequence is
// read: composer-model.js's defaultRouting picks a cell's default source and
// destination by lowest sequence.
type ComposerRoutingNode struct {
	CoreNodeName string `json:"core_node_name"`
	Role         string `json:"role"`
	Sequence     int    `json:"sequence"`
}

// DropRefusedRows takes out every routing row LegRefusal refuses in its role (a
// lane in any role; a member of a group, or a name Core's list does not hold,
// as a source or a destination), so the composer offers no chip on a leg the
// claim save would refuse. A row can be there from before the routing-set save
// refused one, or derived from a claim stored before. With no node list heard
// yet nothing is refused and every row stays.
func (d *ComposerData) DropRefusedRows(kinds CoreNodeKinds) {
	if d == nil || kinds.Empty() {
		return
	}
	kept := d.Routing[:0]
	for _, r := range d.Routing {
		if kinds.LegRefusal(r.Role, r.CoreNodeName) == "" {
			kept = append(kept, r)
		}
	}
	d.Routing = kept
}

// ComposerPreset is one preset card.
type ComposerPreset struct {
	// ID is the preset's row id as a string: a tap has to resolve to one
	// version, and two versions of a name share the name. No version rides
	// the card: the card draws none, and the desktop's preset table reads
	// every version from /presets.
	ID   string `json:"id"`
	Name string `json:"name"`
	// Mode is the choreography its cells carry, for the card's glyph. Blank
	// when a preset mixes modes — the card then draws the empty glyph rather
	// than picking one of them to stand for the rest.
	Mode string `json:"mode,omitempty"`
	// Where is the shape's positions, and Use is how many parts run it: the
	// card's second and third lines, `PLN_01 / PLN_04` over `used by 7
	// parts`. Two fields, not one string, so the card decides the line break:
	// one line carrying both was cut off at the card's width, count and all.
	Where string `json:"where,omitempty"`
	Use   string `json:"use,omitempty"`
	// Cells is the preset's flow, keyed by position, in the composer's own
	// cell shape.
	Cells map[string]FlowCell `json:"cells,omitempty"`
	// Slots is the parts this recipe takes (domain.PayloadSlots), in picture
	// order: the station's "two off?" question reads how many make parts, and
	// its fit rule reads how many there are.
	Slots []Slot `json:"slots,omitempty"`
	// LastMoves is the pick step's pre-fill (RecipeLastUsedMoves): recipe
	// node → the node the last style that used this recipe on this cell has
	// it at, kept only where Spots allows it (LegalSpotMoves), so the screen
	// never opens on a layout the mint would refuse. Absent when no style
	// used it, and the step suggests Cells' own nodes. A suggestion only: the
	// step is always shown, and both surfaces read it as shipped.
	LastMoves map[string]string `json:"last_moves,omitempty"`
	// Spots is where each of the recipe's places may go on the Spots step
	// (RecipeSpots): its node, its job, the spot it serves and its targets,
	// and on a grouped recipe its group, where it may stand at each of its
	// group's spots (at) and what a spot's move brings with it (carry).
	// The HMI lights the targets and restates nothing; the mint refuses any
	// other move (RefuseSpotMoves).
	Spots []RecipeSpot `json:"spots,omitempty"`
	// Stale is a sentence for each thing that stops this recipe running on this
	// process now (ReadRecipe's findings): a routing role with no node, and each
	// node it names that the process no longer has. The mint refuses such a
	// recipe by the first of them; the HMI draws its card with them and does not
	// offer it, and the desktop's recipe row says the same words.
	Stale []string `json:"stale,omitempty"`
	// Groups is the recipe's groups as stored (RecipeGroup), absent on a
	// recipe with none. The station's read carries them without Advanced:
	// nothing on the station reads it, and the mint takes it from the stored
	// recipe, never from a body. The desktop's carries it, so a group's
	// Advanced round-trips through the draft.
	Groups []RecipeGroup `json:"groups,omitempty"`
}

// ComposerPartRow is one row of the station's part list: the code, the
// catalog's name for it, and the CATID a scan of it carries when a one-part
// style expects one.
type ComposerPartRow struct {
	Code  string `json:"code"`
	Name  string `json:"name,omitempty"`
	CATID string `json:"catid,omitempty"`
}
