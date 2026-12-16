package store

import "shingoedge/store/processes"

// ClaimPrecedence names which style's claim governs a node when a process is
// mid-changeover and both its active and its target style claim the node. A
// value, comparable with ==: ActiveStyleFirst and TargetStyleFirst order the
// process's two styles; ExactStyle(id) names one style and falls back to
// nothing. The two answers differ, so a caller picks one by name.
//
// None of them sees a carrier: ResolveNodeClaim reads the process's
// ActiveStyleID and TargetStyleID and nothing else. What stands on a node is
// the runtime row's domain.RuntimeState.LinesidePayloadCode.
type ClaimPrecedence struct {
	order precedenceOrder
	style int64 // ExactStyle's style
}

type precedenceOrder int

const (
	activeFirst precedenceOrder = iota
	targetFirst
	exactStyle
)

var (
	// ActiveStyleFirst prefers the active style's claim, falling back to the
	// target for a freshly added node the active style does not claim yet: the
	// question for anything describing the cell as configured now (a release, an
	// evacuation's geometry). It does not say what carrier is on the node, nor
	// whose a counted tick is (ExactStyle).
	// PIN: TestResolveNodeClaim_Precedence
	// PIN: TestResolveNodeClaim_FallbackOnlyWhenTheFirstChoiceIsSilent
	ActiveStyleFirst = ClaimPrecedence{order: activeFirst}

	// TargetStyleFirst prefers the target style's claim: mid-changeover a new
	// order fetches the incoming style's material, so the target claim should
	// name its payload and routing. It is the question to ask while the thing
	// asked about does not exist yet; asked about a carrier already on the cell,
	// it gives the incoming style's answer about the outgoing style's bin.
	// PIN: TestResolveNodeClaim_Precedence
	TargetStyleFirst = ClaimPrecedence{order: targetFirst}
)

// ExactStyle resolves the claim of one named style and nothing else: the
// counter walk's question, "what does the style this tick was made under claim
// at this node". With the active style named it answers what ActiveStyleFirst
// answers with any other style's claim dropped.
// PIN: TestResolveExact_EqualsActiveFirstPlusGuard
func ExactStyle(styleID int64) ClaimPrecedence {
	return ClaimPrecedence{order: exactStyle, style: styleID}
}

// ResolveNodeClaim returns the style_node_claims row governing this node under
// the given precedence, or nil for every reason a lookup can fail. A caller
// should read nil as "no opinion", not as a default.
func (db *DB) ResolveNodeClaim(process *processes.Process, node *processes.Node, p ClaimPrecedence) *processes.NodeClaim {
	if process == nil || node == nil {
		return nil
	}
	for _, styleID := range claimStyleOrder(process, p) {
		if styleID == nil {
			continue
		}
		if claim, err := db.GetStyleNodeClaimByNode(*styleID, node.CoreNodeName); err == nil && claim != nil {
			return claim
		}
	}
	return nil
}

// claimStyleOrder is the precedence itself, as a list of styles to try. It is
// shared by ResolveNodeClaim (a row per node) and NodeClaimSet.Resolve (rows in
// hand) so the two cannot disagree on which style wins; a reversed pair would
// show mid-changeover and nowhere else, past any single-style fixture.
// PIN: TestNodeClaimSet_MatchesThePerNodeResolver
func claimStyleOrder(process *processes.Process, p ClaimPrecedence) [2]*int64 {
	switch p.order {
	case targetFirst:
		return [2]*int64{process.TargetStyleID, process.ActiveStyleID}
	case exactStyle:
		style := p.style
		return [2]*int64{&style, nil}
	default:
		return [2]*int64{process.ActiveStyleID, process.TargetStyleID}
	}
}

// NodeClaimSet answers ResolveNodeClaim's question for a whole node walk from
// rows read once (NodeClaimsForStyles), instead of a point query per node on a
// store held to one SQLite connection (store.Open sets SetMaxOpenConns(1)).
//
// It hands back the same pointer for the same claim. Two process_nodes can name
// one core node, and the level sweep's evaluateCellLevel stamps
// BelowReorderSince on the claim it is handed; a copy per node would let the
// second node re-stamp a falling edge already recorded, moving the episode's
// start time.
// PIN: TestNodeClaimSet_SharesOneClaimPerRow
type NodeClaimSet struct {
	byStyle map[int64]map[string]*processes.NodeClaim
}

// ClaimStyleIDs collects every style ActiveStyleFirst or TargetStyleFirst could
// consult for these processes: their active and target styles, nils dropped.
// The caller passes the result to NodeClaimsForStyles. An ExactStyle walk names
// its own styles.
func ClaimStyleIDs(procs ...*processes.Process) []int64 {
	out := make([]int64, 0, 2*len(procs))
	for _, p := range procs {
		if p == nil {
			continue
		}
		for _, styleID := range claimStyleOrder(p, ActiveStyleFirst) {
			if styleID != nil {
				out = append(out, *styleID)
			}
		}
	}
	return out
}

// NodeClaimsForStyles reads every live claim on the given styles in one query.
func (db *DB) NodeClaimsForStyles(styleIDs []int64) (*NodeClaimSet, error) {
	return NodeClaimsForStylesOn(db.DB, styleIDs)
}

// NodeClaimsForStylesOn is NodeClaimsForStyles on ex, the database or a
// transaction (the counted poll's).
func NodeClaimsForStylesOn(ex processes.DBTX, styleIDs []int64) (*NodeClaimSet, error) {
	byStyle, err := processes.ClaimsByNodeForStyles(ex, styleIDs)
	if err != nil {
		return nil, err
	}
	return &NodeClaimSet{byStyle: byStyle}, nil
}

// Resolve is ResolveNodeClaim against the rows this set already holds. A style
// the set was not built for resolves to nil, which is the same "no opinion" a
// failed lookup gives — so a caller that forgets a style gets no claim rather
// than the wrong one.
func (s *NodeClaimSet) Resolve(process *processes.Process, node *processes.Node, p ClaimPrecedence) *processes.NodeClaim {
	if s == nil || process == nil || node == nil {
		return nil
	}
	for _, styleID := range claimStyleOrder(process, p) {
		if styleID == nil {
			continue
		}
		if claim := s.byStyle[*styleID][node.CoreNodeName]; claim != nil {
			return claim
		}
	}
	return nil
}
