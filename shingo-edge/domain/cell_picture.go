package domain

import (
	"slices"
	"sort"

	"shingo/protocol"
)

// cell_picture.go — the data behind the station's read-only picture of its
// cell: the press positions in their true relative arrangement, the running
// style's choreography on them, and the dock the bins come from and go to.
//
// Built here, in Go, from three things the Edge already holds — the process's
// nodes, the active style's claims, and the scene geometry cache — so the
// screen draws what it is handed and the join rule lives in one testable
// place. The renderer (operator-flow.js) adds nothing to it.

// CellPicture is one station's cell. Positions is every press position in
// process_nodes.sequence order; Geometry says whether every one of them was
// placed on the map. The relation picture reads the coordinates for which
// spot stands beside which, never for distances; when Geometry is false it
// draws the module picture in sequence order with one line saying so ("Shown
// in order: PLN_008 is not on the plant map", operator-flow.js). It is never
// nil for a station: a cell with no nodes is an empty picture, not a missing
// one.
type CellPicture struct {
	Positions []CellPosition `json:"positions"`
	Geometry  bool           `json:"geometry"`
	// Version is the token the station poll carries in place of this whole
	// structure (CellPictureVersion): the picture a page holds is current
	// while its Version equals the one on the last view. It is stamped on the
	// picture, not only the view, because the fetch and the poll are separate
	// reads and the picture may be built from newer facts than the version
	// that sent the page to fetch it: the next poll then already matches.
	Version string `json:"version,omitempty"`
	// Groups is NGRP name to member node names, for the dock strip's member
	// line, kept to the groups this picture's claims name (groupsNamedBy): its
	// one reader (composer-model.js's membersOf) indexes the inbound source
	// and the outbound destination only. Empty when the node list has not
	// arrived. The picture carries no scene revision and no map points: the
	// reads that carry the geometry carry its revision (ComposerMap, the
	// station's scene door).
	Groups map[string][]string `json:"groups,omitempty"`
	// Staging is where a bin rests during this cell's swap: the lanes the
	// running flow parks at and, on the composer's picture, the ones the
	// routing set offers. Its own list, not a kind of Position: a member of
	// Positions is one an operator may claim, and every reader of Positions
	// would need a guard against a supermarket lane. A staging node that is a
	// position of the cell stays a position, captioned by its PartnerKind.
	Staging []CellStaging `json:"staging,omitempty"`
}

// CellStaging is one staging slot beside the cell. Field is the claim's own
// column that named this lane, `inbound_staging` or `outbound_staging`, so the
// card's caption, the position panel's row and a server refusal about it are
// one word. A card nothing uses yet carries neither Field nor PartnerOf, which
// is what "offered" means.
type CellStaging struct {
	CoreNodeName string   `json:"core_node_name"`
	X            *float64 `json:"x,omitempty"`
	Y            *float64 `json:"y,omitempty"`
	// PartnerOf is the position whose swap parks here, empty on an offered
	// lane. PartnerKind is "staging" — the value CellPosition already uses for
	// exactly this relationship, not a second word for it.
	PartnerOf   string `json:"partner_of,omitempty"`
	PartnerKind string `json:"partner_kind,omitempty"`
	Field       string `json:"field,omitempty"`
	// Serves is every position whose running claim stages here, inbound or
	// outbound, in picture order: the relation picture centres the lane under
	// all of them, where PartnerOf names the first only. Empty on an offered
	// lane.
	Serves []string `json:"serves,omitempty"`
}

// CellPosition is one press position. X/Y are the bin location's scene
// coordinates (the GeneralLocation row), nil when the map has no such row,
// which the picture renders as the schematic. Role is about the running
// style: "front" for a position it claims, "back" for one a claim uses as its
// on-deck (PartnerKind "deck") or staging (PartnerKind "staging") position,
// "" when it does not use it. Kind is about the press: "back" for a position
// any of the process's styles uses as a partner slot, "front" otherwise. An
// unused card is captioned by its Kind, since the press does not change shape
// when the style does.
type CellPosition struct {
	CoreNodeName string     `json:"core_node_name"`
	Sequence     int        `json:"sequence"`
	X            *float64   `json:"x,omitempty"`
	Y            *float64   `json:"y,omitempty"`
	Role         string     `json:"role,omitempty"`
	Kind         string     `json:"kind"`
	Claim        *CellClaim `json:"claim,omitempty"`
	PartnerOf    string     `json:"partner_of,omitempty"`
	PartnerKind  string     `json:"partner_kind,omitempty"`
	// StationID is the operator station the node is bound to, 0 for a node
	// bound to none (a back or staging slot the press shares). It is what
	// marks a position as this station's: a row may move only to its own
	// station's positions or a stationless one (composer-model positionChoices),
	// so the desktop, which draws every station of the process, offers what
	// the station's HMI offers and never an unloader's window.
	StationID int64 `json:"station_id,omitempty"`
	// Curtain is the node's light-curtain switch (Node.CurtainEnabled): the
	// Processes page draws a style's Curtain required only where it is on.
	Curtain bool `json:"curtain,omitempty"`
}

// CellClaim is the slice of a NodeClaim the picture reads: the choreography,
// the part, the partner positions and the dock.
type CellClaim struct {
	SwapMode            string `json:"swap_mode"`
	PayloadCode         string `json:"payload_code"`
	PairedCoreNode      string `json:"paired_core_node,omitempty"`
	InboundStaging      string `json:"inbound_staging,omitempty"`
	OutboundStaging     string `json:"outbound_staging,omitempty"`
	InboundSource       string `json:"inbound_source,omitempty"`
	OutboundDestination string `json:"outbound_destination,omitempty"`
	// KeyRoute is the ordered waypoints SEER is told to drive for this claim's
	// supply trip: the route strip says their order and direction by name.
	KeyRoute []string `json:"key_route,omitempty"`
	// RefillBy is who brings an index press's back its next carrier, blank for
	// Robot 1 (the default). The board's lines and robots read it.
	// PIN: TestCellPicture_AnIndexPressSaysWhoRefillsIt.
	RefillBy protocol.RefillBy `json:"refill_by,omitempty"`
}

// CellPictureInput is everything BuildCellPicture reads.
type CellPictureInput struct {
	// StationID is the station the picture is for; a node is a position of
	// this cell when it is bound to this station, or when the running style
	// names it as a partner (see cellPositionNames).
	StationID int64
	// Nodes is every live node of the process, not only this station's:
	// partner and staging positions are usually stationless rows, so a list
	// scoped to the station would leave the picture with the front cards and
	// none of the cards they trade bins with. Both callers fill it from
	// store/processes.ListNodesByProcess, which leaves deleted rows out;
	// cellPositionNames drops deleted and disabled rows all the same, since
	// the input is exported.
	Nodes []Node
	// Claims is the running style's claims by core node name. Nil when no
	// style is running.
	Claims map[string]NodeClaim
	// BackPositions is every position any of the process's styles names as
	// a partner slot (paired, inbound or outbound staging) —
	// the press's back positions, whichever style is running. Nil reads as
	// "none known", and the running claims' partners still count.
	BackPositions map[string]bool
	// Geometry is the scene cache, nil before the first full sync.
	Geometry *SceneGeometry
	// Groups is NGRP name → members, as the engine retained them. The whole
	// plant's; the builder keeps the entries this picture's claims name and
	// drops the rest. See CellPicture.Groups.
	Groups map[string][]string
	// Version is the token the poll compares against, stamped onto the
	// picture. Built by CellPictureVersion from the same facts.
	Version string
	// StagingOffers is the process's enabled staging-role routing nodes: what
	// this cell may park at, whether or not the running flow does. Set on
	// the composer's read and empty on the board's, which draws the staging the
	// running flow names and nothing it merely could name.
	StagingOffers []string
}

// groupsNamedBy keeps the NGRP entries the picture's own claims reach for: the
// dock strip draws a member line under the inbound source and the outbound
// destination, and under nothing else. Nil rather than an empty map when
// nothing is named, so `omitempty` takes the field off the wire.
func groupsNamedBy(all map[string][]string, positions []CellPosition) map[string][]string {
	if len(all) == 0 {
		return nil
	}
	var out map[string][]string
	for i := range positions {
		c := positions[i].Claim
		if c == nil {
			continue
		}
		for _, name := range []string{c.InboundSource, c.OutboundDestination} {
			if name == "" {
				continue
			}
			members, known := all[name]
			if !known {
				continue
			}
			if out == nil {
				out = make(map[string][]string, 2)
			}
			out[name] = members
		}
	}
	return out
}

// LocateCellPosition is THE JOIN RULE: a core node name is placed at the
// scene point with the same instance_name whose class is GeneralLocation —
// the bin location. Not the ActionPoint that row's point_name names (the
// robot's approach pose, half a metre off), and not the label, which a map
// may leave blank. ok is false when the map has no such row, and false is
// "unplaced", not (0,0).
func LocateCellPosition(g *SceneGeometry, coreNodeName string) (x, y float64, ok bool) {
	if g == nil || coreNodeName == "" {
		return 0, 0, false
	}
	p, found := g.Points[coreNodeName]
	if !found || p.ClassName != "GeneralLocation" {
		return 0, 0, false
	}
	return p.X, p.Y, true
}

// cellPositionNames is the position set of one station's cell: the live,
// enabled nodes bound to the station, plus every position the process's
// styles lean on (an index claim's back position, a swap's stagings, and the
// press-wide BackPositions, so the back slots are drawn between styles too),
// which are ordinarily stationless rows. On a station's picture a node bound
// to no station and named by no claim is not drawn. stationID 0 is the
// desktop's scope: every live, enabled node of the process, one on no screen
// included, since a process's positions come before its screens.
// PIN: TestCellPicture_TheDesktopDrawsAPositionOnNoScreen.
func cellPositionNames(stationID int64, nodes []Node, claims map[string]NodeClaim, backPositions map[string]bool) map[string]bool {
	partners := map[string]bool{}
	for name := range backPositions {
		partners[name] = true
	}
	for _, c := range claims {
		// THE INDEX POSITION BY NAME (ExtensionPositions, the one derivation).
		// The two STAGING nodes are a different question (where a bin is
		// parked, not which nodes the cell occupies) and stay their own list.
		for _, name := range c.ExtensionPositions() {
			partners[name] = true
		}
		for _, name := range []string{c.InboundStaging, c.OutboundStaging} {
			if name != "" {
				partners[name] = true
			}
		}
	}
	out := map[string]bool{}
	for _, n := range nodes {
		if n.DeletedAt != nil || !n.Enabled {
			continue
		}
		// The desktop (station 0) draws every live position, one on no
		// screen included.
		bound := stationID == 0 ||
			(n.OperatorStationID != nil && *n.OperatorStationID == stationID)
		if bound || partners[n.CoreNodeName] {
			out[n.CoreNodeName] = true
		}
	}
	return out
}

// BuildCellPicture assembles the picture. Pure: it reads its input and
// returns a value, so the join and the roles are tested without a database.
func BuildCellPicture(in CellPictureInput) *CellPicture {
	pic := &CellPicture{Version: in.Version}
	names := cellPositionNames(in.StationID, in.Nodes, in.Claims, in.BackPositions)

	// Partner roles first, so a back position knows whose it is.
	type partner struct{ of, kind string }
	partners := map[string]partner{}
	for front, c := range in.Claims {
		// Same question, same name: the positions behind the front node.
		// ExtensionPositions drops the blanks, so the guard the literal needed
		// goes with it.
		for _, deck := range c.ExtensionPositions() {
			if _, taken := partners[deck]; !taken {
				partners[deck] = partner{of: front, kind: "deck"}
			}
		}
		for _, stg := range []string{c.InboundStaging, c.OutboundStaging} {
			if stg != "" {
				if _, taken := partners[stg]; !taken {
					partners[stg] = partner{of: front, kind: "staging"}
				}
			}
		}
	}

	placed := 0
	seen := map[string]bool{}
	for _, n := range in.Nodes {
		if !names[n.CoreNodeName] || seen[n.CoreNodeName] {
			continue
		}
		seen[n.CoreNodeName] = true
		pos := CellPosition{CoreNodeName: n.CoreNodeName, Sequence: n.Sequence}
		if n.OperatorStationID != nil {
			pos.StationID = *n.OperatorStationID
		}
		pos.Curtain = n.CurtainEnabled
		if x, y, ok := LocateCellPosition(in.Geometry, n.CoreNodeName); ok {
			pos.X, pos.Y = &x, &y
			placed++
		}
		pos.Kind = "front"
		if _, isPartner := partners[n.CoreNodeName]; isPartner || in.BackPositions[n.CoreNodeName] {
			pos.Kind = "back"
		}
		if c, ok := in.Claims[n.CoreNodeName]; ok {
			pos.Role = "front"
			cc := &CellClaim{
				SwapMode: string(c.SwapMode), PayloadCode: c.PayloadCode,
				PairedCoreNode: c.PairedCoreNode,
				InboundStaging: c.InboundStaging, OutboundStaging: c.OutboundStaging,
				InboundSource: c.InboundSource, OutboundDestination: c.OutboundDestination,
				KeyRoute: append([]string(nil), c.KeyRoute...),
			}
			if r := c.RefillBy.OrDefault(); r != protocol.RefillByClearingRobot {
				cc.RefillBy = r
			}
			pos.Claim = cc
		} else if p, ok := partners[n.CoreNodeName]; ok {
			pos.Role, pos.PartnerOf, pos.PartnerKind = "back", p.of, p.kind
		}
		pic.Positions = append(pic.Positions, pos)
	}
	pic.Groups = groupsNamedBy(in.Groups, pic.Positions)
	sort.SliceStable(pic.Positions, func(i, j int) bool {
		a, b := pic.Positions[i], pic.Positions[j]
		if a.Sequence != b.Sequence {
			return a.Sequence < b.Sequence
		}
		return a.CoreNodeName < b.CoreNodeName
	})
	// GEOMETRY IS ABOUT THE POSITIONS, and the staging cards are built after
	// it is decided for exactly that reason. A staging lane the map does not
	// carry must not flip a cell whose every position IS placed into the
	// schematic — the cards are laid in their own band, so an unplaced one
	// costs its own card a coordinate and nothing else.
	pic.Geometry = len(pic.Positions) > 0 && placed == len(pic.Positions)
	pic.Staging = stagingCards(in, pic.Positions)
	return pic
}

// stagingCards is the staging list: the lanes the running claims park at, then
// the ones the routing set offers, minus anything that is a position of this
// cell, each with the positions it serves. From the claims in hand: no
// statement.
//
// SORTED BY NAME, not by the order the claims happened to iterate in: the
// claims arrive from a map, and a band of cards that reshuffled itself between
// two draws of the same flow would be a picture that moves while nothing does.
func stagingCards(in CellPictureInput, positions []CellPosition) []CellStaging {
	isPosition := make(map[string]bool, len(positions))
	for _, p := range positions {
		isPosition[p.CoreNodeName] = true
	}
	byName := map[string]CellStaging{}
	add := func(name, partnerOf, field string) {
		if name == "" || isPosition[name] {
			return
		}
		// FIRST CLAIM WINS, like the partner map above: two flows parking at one
		// lane is one card, captioned for whichever position the picture met
		// first, and a second card for the same lane would be the same place
		// drawn twice.
		if existing, taken := byName[name]; taken && existing.PartnerOf != "" {
			return
		}
		card := CellStaging{CoreNodeName: name, PartnerOf: partnerOf, Field: field}
		if partnerOf != "" {
			card.PartnerKind = "staging"
		}
		if x, y, ok := LocateCellPosition(in.Geometry, name); ok {
			card.X, card.Y = &x, &y
		}
		byName[name] = card
	}
	// In picture order, so "first" is the same position on every read: a map
	// range over the claims captioned a shared lane for a different position
	// each time. The same walk gathers each lane's full set of users.
	serves := map[string][]string{}
	for _, p := range positions {
		c, ok := in.Claims[p.CoreNodeName]
		if !ok {
			continue
		}
		add(c.InboundStaging, p.CoreNodeName, "inbound_staging")
		add(c.OutboundStaging, p.CoreNodeName, "outbound_staging")
		for _, lane := range []string{c.InboundStaging, c.OutboundStaging} {
			if lane != "" && !isPosition[lane] && !slices.Contains(serves[lane], p.CoreNodeName) {
				serves[lane] = append(serves[lane], p.CoreNodeName)
			}
		}
	}
	for _, name := range in.StagingOffers {
		add(name, "", "")
	}
	out := make([]CellStaging, 0, len(byName))
	for name, card := range byName {
		card.Serves = serves[name]
		out = append(out, card)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CoreNodeName < out[j].CoreNodeName })
	return out
}
