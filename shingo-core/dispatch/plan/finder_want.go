package plan

import (
	"shingocore/dispatch/binresolver"
	"shingocore/domain"
	"shingocore/store/bins"
	"shingocore/store/loaders"
	"shingocore/store/nodes"
)

// finder_want.go — which carrier TYPE an empty should be: the kanban
// episode's type, else the loader window's derivation, else what fits where the
// carrier is set down. Its sibling requiresFullCarrier (finder.go) answers
// full-vs-partial, not which type.

// WantedBinType decides which carrier type an empty going to a loader window
// should be, from the loader's declared carrier mix: the type it is most short
// of (the quota, its intent) among those this window physically fits (the
// capability, which is hard), measured against what stands at the loader's
// windows now, which Core reads itself. A declared mix is honoured, not
// approximated: if the short type is nowhere, the pull waits rather than take
// another. A loader with no mix takes any carrier its own payloads may ride
// (the no-mix arm in wantedEmpty); this returns that type when there is exactly
// one and "" when there are several or any is fine. The finder searches by the
// set; this single-code form is what the mix tests read.
func (f *Finder) WantedBinType(need Need) string {
	if types, _ := f.wantedEmpty(need); len(types) == 1 {
		return types[0]
	}
	return ""
}

// WantedHeight is the height the empty finders rank need's empties by
// (wantedEmpty): the stated want, else the height wanted where the carrier is
// set down, the zero Height for none. Its reader is the re-aim of a waiting
// empty pull (dispatch's finderTakesFront), which ranks two carts by it.
func (f *Finder) WantedHeight(need Need) domain.Height {
	_, h := f.wantedEmpty(need)
	return h
}

// oneType is a single derived code as a set: "" (nothing said) is nil, any.
func oneType(code string) []string {
	if code == "" {
		return nil
	}
	return []string{code}
}

// wantedEmpty is what an empty should be: types is WantedBinType's answer as a
// set (nil any carrier, one code that type, several any of them, which only
// the no-mix loader arm answers), and height the height in layers wanted where
// it is set down (store.DB.GetSetDownNode): 0 at a fed press cell's core node,
// else the payload's tote layers, the zero Height for none. The finders and the
// loader pool rank by it, and tops & bottoms answers Layers(0) only
// (Height.Admits); it rides the destination read already made. A stated
// height (Need.Height) wins over the derivation; the type derives as any
// empty's does, so a part riding two tote carriers takes tops & bottoms of
// either.
// PIN: TestToteWant_TheShape (store/bins)
// PIN: TestToteWant_ReachesTheFinder (dispatch)
// PIN: TestToteWant_NoNumbersAddNoStatement (dispatch)
// PIN: TestToteWant_ThePoolsStatements (dispatch)
func (f *Finder) wantedEmpty(need Need) (types []string, height domain.Height) {
	types, height = f.derivedEmpty(need)
	if need.Intent == IntentEmpty && need.Exact() {
		height = need.Height
	}
	return types, height
}

// derivedEmpty is wantedEmpty's answer for a need that states no want: the
// kanban episode's type, else the loader window's derivation, else
// what fits where the carrier is set down, and the height wanted there.
func (f *Finder) derivedEmpty(need Need) (types []string, height domain.Height) {
	if need.Intent != IntentEmpty {
		return nil, domain.Height{}
	}

	// An ask whose origin names an open kanban episode sources the type that
	// episode is short of and does not re-derive: a re-derived type could differ
	// from the one the keeper counts, and its level would not converge. Asked
	// before the DeliveryNode guard (a keeper ask delivers to a slot, not a
	// window); a read failure answers "", an untyped ask the next tick corrects.
	if code := f.keeperAsk(need).BinType; code != "" {
		return []string{code}, domain.Height{}
	}

	// ── The loader derivation. Needs a destination WINDOW to derive from. ────
	if need.DeliveryNode == "" {
		code, height := f.typeFromDestinationPosition(need, nil)
		return oneType(code), height
	}
	dest, destHeight, err := f.db.GetSetDownNode(need.DeliveryNode, need.PayloadCode)
	if err != nil || dest == nil {
		code, height := f.typeFromDestinationPosition(need, nil)
		return oneType(code), height
	}
	// The want is the set-down node's; a delivery node that is not where the
	// carrier is set down says nothing about its height.
	if need.SetDownNode == need.DeliveryNode {
		height = destHeight
	}
	// The home and, in the same read, the carrier types the window's payloads
	// may ride — so the no-mix arm below costs no statement the quota read did
	// not already pay for.
	home, carriers, err := f.db.GetLoaderHomeCarriers(dest.ID)
	if err != nil || home == nil {
		code, height := f.typeFromDestinationPosition(need, &setDown{dest, destHeight})
		return oneType(code), height
	}
	quotas, err := f.db.ListLoaderQuotas(home.LoaderID)
	if err != nil {
		return nil, height
	}
	if len(quotas) == 0 {
		// No mix: any carrier the loader's own payloads may ride, not any in
		// the plant, since a full on a carrier its part may not ride is no
		// source (helpers.PayloadBinTypeRuleArm); nil when a payload has no
		// rows. PIN: TestReplenishAsk_NoMixTakesACarrierItsPartMayRide (dispatch)
		// PIN: TestReplenishAsk_NoMixWaitsRatherThanTakeTheWrongCarrier (dispatch)
		return carriers, height
	}
	homes, err := f.db.ListLoaderHomes(home.LoaderID)
	if err != nil {
		return nil, height
	}
	nodeIDs := make([]int64, 0, len(homes))
	for _, h := range homes {
		nodeIDs = append(nodeIDs, h.PositionNodeID)
	}
	resident, err := f.db.ListBinsByNodes(nodeIDs)
	if err != nil {
		return nil, height
	}
	have := map[string]int{}
	for _, b := range resident {
		have[b.BinTypeCode]++
	}
	// What this window can physically take: the one carrier question
	// (binresolver.CarrierAllowedAt) of its Allowed Bin Types, the window's one
	// carrier list, read once for every line of the mix. None declared takes
	// anything; a list that cannot be read asks for nothing.
	reads := &binresolver.FenceReads{DB: f.db}
	if _, err := reads.GetEffectiveBinTypes(dest.ID); err != nil {
		return nil, height
	}
	fits := func(q loaders.Quota) bool {
		ok, err := binresolver.CarrierAllowedAt(reads, dest.ID, q.BinTypeID)
		return err == nil && ok
	}
	// The most starved type this window can hold, as a proportion of what was
	// asked for: holding 0 of 1 is more urgent than 2 of 3, though both are one
	// short. Compared by cross-multiplication so the arithmetic stays integral;
	// ties break on the type code, so the answer is stable.
	var best string
	var bestGap, bestWant int
	for _, q := range quotas {
		gap := q.Want - have[q.BinTypeCode]
		if gap <= 0 || q.Want <= 0 || !fits(q) {
			continue
		}
		switch {
		case best == "",
			gap*bestWant > bestGap*q.Want,
			gap*bestWant == bestGap*q.Want && q.BinTypeCode < best:
			best, bestGap, bestWant = q.BinTypeCode, gap, q.Want
		}
	}
	return oneType(best), height
}

// NoToteCarrier names a shortage wait for tops & bottoms whose part's carrier
// rule names no tote carrier (CauseFinderNoToteCarrier): no tops & bottoms is a
// carrier that part may ride, so nothing arriving ends the wait, and "waiting
// for tops & bottoms" would send a person looking for a cart that cannot serve
// it. It stays a wait, and what it says is the configuration to fix. Asked
// after Pick by dispatch's doors onto
// the cascade. One read (the part's rule), only for a tops & bottoms need that
// waits on a shortage; every other plan is returned as it came. A rule that
// cannot be read leaves the shortage as it was.
func (f *Finder) NoToteCarrier(need Need, p Plan) Plan {
	if p.Outcome != OutcomeWait || ParkKind(need) != KindTopsAndBottoms || need.PayloadCode == "" {
		return p
	}
	switch p.Cause {
	case CauseFinderGroupEmpty, CauseFinderPoolEmpty, CauseFinderNodeEmpty, CauseFinderPlantEmpty,
		CauseFinderNoEmptyOfType:
	default:
		return p
	}
	rule, err := f.db.LoadBinTypeRule(need.PayloadCode)
	if err != nil {
		f.debug("finder: carrier rule for %q unreadable: %v", need.PayloadCode, err)
		return p
	}
	if rule.PermitsATote() {
		return p
	}
	p.Cause = CauseFinderNoToteCarrier
	p.Params.NoToteCarrier = true
	return p
}

// emptyFenceFor builds the kanban fence for one need. ProcessNode decides
// whether this asker is supported at a strict group, and OriginGroup whether
// the ask is filling a group it may therefore not source from; both come off
// the order. Every need is an ask (EmptyFence.Asking), so a need naming no
// press is an outsider at every strict kanban; a group that is not a strict
// kanban fences nobody. A read failure returns no origin rather than refusing
// to source: a carrier taken from the group the ask fills is corrected next
// tick, where fencing everything would stall the plant on one bad read. The
// group's sources ride the same read, for the plant-wide finders; a keeper's
// ask names none (TestKanbanPin_TheKeepersAskIsBornWithNoSource).
func (f *Finder) emptyFenceFor(need Need) bins.EmptyFence {
	ep := f.keeperAsk(need)
	return bins.EmptyFence{ProcessNode: need.ProcessNode, OriginGroup: ep.Group, Sources: ep.Sources, Asking: true}
}

// keeperAsk is the need's open kanban episode: the read Pick has already made
// (Need.episode) or the one read of it now. The zero value for a need with no such
// origin, and for a read that failed: see derivedEmpty and emptyFenceFor for why
// each of its readers takes that direction.
func (f *Finder) keeperAsk(need Need) nodes.KanbanEpisode {
	if need.episode != nil {
		return *need.episode
	}
	if need.OriginID == "" || need.Intent != IntentEmpty {
		return nodes.KanbanEpisode{}
	}
	ep, err := f.db.KanbanEpisodeOf(need.OriginID)
	if err != nil {
		f.debug("finder: kanban episode for origin %s: %v", need.OriginID, err)
		return nodes.KanbanEpisode{}
	}
	return ep
}

// typeFromDestinationPosition is outflow typing: an empty pull has no payload
// to reason from, so the type is what physically fits where the carrier is set
// down next (need.SetDownNode, not the asker need.ProcessNode), by that
// position's effective bin types. Exactly one type is a statement; zero or
// several leave the choice to the cascade's ordering. It runs only where the
// loader derivation had nothing to say, and a plant with no per-position types
// gets "". delivery is the need's delivery node when the caller already read
// it, so a simple order's destination costs no second lookup.
// PIN: TestPlainRetrieveEmpty_TypedByItsDestinationsOneAdmittedType (engine)
// PIN: TestOutflowTyping_TheAskerIsNotTheDestination (dispatch)
func (f *Finder) typeFromDestinationPosition(need Need, delivery *setDown) (string, domain.Height) {
	if need.SetDownNode == "" {
		return "", domain.Height{}
	}
	at := delivery
	if at == nil || need.SetDownNode != need.DeliveryNode {
		n, height, err := f.db.GetSetDownNode(need.SetDownNode, need.PayloadCode)
		if err != nil || n == nil {
			return "", domain.Height{}
		}
		at = &setDown{n, height}
	}
	types, err := f.db.GetEffectiveBinTypes(at.node.ID)
	if err != nil || len(types) != 1 {
		return "", at.height
	}
	return types[0].Code, at.height
}

// setDown is a destination read: the node, and the height an empty is wanted
// at there (the zero Height for none).
type setDown struct {
	node   *nodes.Node
	height domain.Height
}
