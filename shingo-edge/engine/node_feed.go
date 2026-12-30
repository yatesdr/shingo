package engine

import (
	"encoding/json"
	"fmt"
	"log"

	"shingo/protocol"
	"shingoedge/corecopy"
	"shingoedge/domain"
)

// node_feed.go — applying Core's node list and catalog, whether they came as
// a reply to an ask or as a feed Core sent because a heartbeat's digest
// differed. The two arrive on the same subjects and apply the same way.

// ApplyNodeList applies one node-list message from Core. A digest equal to the
// one held applies none of the values it covers: SetCoreNodes bumps the plant
// generation and rebuilds every station view, SetCoreLoaders rewrites the
// loader cache, and an identical list changes nothing they produce. A reply
// with no digest (an older Core) applies whole. The scene is offered on every
// message: a reply without the whole of one leaves the one held
// (SetSceneGeometry). The digest is held once the loader cache write succeeded,
// so a failed apply leaves the old one and Core sends again; an empty loader
// set from a successful read is a value like any other.
// PIN: TestFeedsPin_NodeListReplyApply, TestApplyNodeList_FailedLoaderWriteKeepsTheOldDigest
func (e *Engine) ApplyNodeList(resp *protocol.NodeListResponse) {
	if resp.Digest == "" || resp.Digest != e.copies.Digest(protocol.FeedNodes) {
		e.takeNodeList(resp)
		e.reportRefusedSetups()
		if e.SetCoreLoaders(resp.Loaders) == nil && resp.Digest != "" {
			e.copies.Hold(protocol.FeedNodes, resp.Digest, nodeListBody(resp))
		}
	}
	e.SetSceneGeometry(resp.SceneRevision, resp.ScenePoints, resp.SceneEdges)
	if resp.SceneRevision != "" {
		e.copies.Hold(protocol.FeedScene, e.SceneRevision(), "")
	}
	// The groups and loaders this reply carried may move the bins watch list;
	// reading it rebuilds it, and a moved list is published at once, or, at a
	// boot, where this reply comes before Core's first ack, on that ack.
	if e.binWatchSource != nil {
		e.binWatchSource()
	}
}

// takeNodeList puts a node list's nodes, carrier lists and carrier families in
// the copies the readers see: one Core sent, or the one a restart read back.
func (e *Engine) takeNodeList(resp *protocol.NodeListResponse) {
	e.SetCoreNodes(resp.Nodes, resp.PlantWide)
	e.setBinTypeFamilies(resp.Family)
	e.SetPayloadBinTypes(resp.PayloadBinTypes)
}

// nodeListBody is a node list as feed_copy keeps it: without its loaders and
// its scene, which have tables of their own. "" is a list that could not be
// encoded, which the next start drops as one it cannot read.
func nodeListBody(resp *protocol.NodeListResponse) string {
	kept := *resp
	kept.Loaders, kept.ScenePoints, kept.SceneEdges, kept.SceneRevision = nil, nil, nil, ""
	body, err := json.Marshal(kept)
	if err != nil {
		log.Printf("engine: encode the node list to keep: %v", err)
	}
	return string(body)
}

// restoreNodeList puts a kept node list back into the readers' copies
// (corecopy Wiring.Restore). Its loaders are in the loader tables, written before it;
// a stop between the two left it no digest to quote (store.ReplaceCoreLoaders).
// PIN: TestNodeListCopy_SurvivesARestart, TestNodeListCopy_AStopAfterTheLoadersHasCoreSendAgain
func restoreNodeList(e *Engine, body string) error {
	resp, err := corecopy.KeptBody(body, func(r *protocol.NodeListResponse) string { return r.Digest })
	if err != nil {
		return err
	}
	e.takeNodeList(resp)
	return nil
}

// ApplyCatalog applies one catalog message from Core and, when it carries a
// digest and the rows landed, holds that digest. A digest equal to the one held
// writes nothing, as ApplyNodeList's: the sync would still commit a
// transaction, move the catalog generation (every reader reads again) and
// redraw the boards; only the received time moves (corecopy.Copies.Hold). A
// reply with no digest (an older Core) applies whole. A held digest is rows
// this Edge has: the one writer of catalog rows beside the feed, a new part's
// answer (applyNewPart), holds none.
// PIN: TestApplyCatalog_TheHeldDigestWritesNothing, TestScenario_OneEdgeBootAgainstAFeedsCore_NodeListAndCatalogCounts
func (e *Engine) ApplyCatalog(resp *protocol.CatalogPayloadsResponse) {
	if resp.Digest != "" && resp.Digest == e.copies.Digest(protocol.FeedCatalog) {
		e.copies.Hold(protocol.FeedCatalog, resp.Digest, "")
		return
	}
	if err := e.HandlePayloadCatalog(resp.Payloads); err == nil && resp.Digest != "" {
		e.copies.Hold(protocol.FeedCatalog, resp.Digest, "")
	}
}

// reportRefusedSetups logs every saved setup the leg rule refuses against the
// node list just applied (domain.CoreNodeKinds.LegRefusal): each live claim's
// legs, each routing row, and each recipe's legs where Core picks. Saved before
// the rule, they still run; the claim editor shows the same sentences on the
// fields. One line each, so the owner can see how the plant is set up. A list
// that says nothing (an older Core, none heard) reports nothing.
func (e *Engine) reportRefusedSetups() {
	lines := e.refusedSetups()
	if len(lines) == 0 {
		return
	}
	log.Printf("engine: %d saved setup(s) name a node the leg rule refuses; they still run, and the editor "+
		"refuses the next save until each is changed:", len(lines))
	for _, l := range lines {
		log.Printf("engine:   %s", l)
	}
}

// refusedSetups is the report's lines: one per refused claim leg, routing row
// and recipe leg, by process, then style and claim, routing set, recipes.
func (e *Engine) refusedSetups() []string {
	kinds := e.CoreNodeKinds()
	if e.db == nil || kinds.Empty() {
		return nil
	}
	procs, err := e.db.ListProcesses()
	if err != nil {
		log.Printf("engine: report of saved setups: list processes: %v", err)
		return nil
	}
	var lines []string
	for _, p := range procs {
		styles, err := e.db.ListStylesByProcess(p.ID)
		if err != nil {
			log.Printf("engine: report of saved setups: styles of %s: %v", p.Name, err)
			continue
		}
		for _, st := range styles {
			claims, err := e.db.ListStyleNodeClaims(st.ID)
			if err != nil {
				log.Printf("engine: report of saved setups: claims of %s / %s: %v", p.Name, st.Name, err)
				continue
			}
			for _, c := range claims {
				for _, f := range kinds.RefusedLegs(domain.InputFromClaim(c)) {
					lines = append(lines, fmt.Sprintf("claim %s / %s at %s: %s: %s",
						p.Name, st.Name, c.CoreNodeName, f.Field, f.Message))
				}
			}
		}
		rows, err := e.db.ListRoutingNodes(p.ID)
		if err != nil {
			log.Printf("engine: report of saved setups: routing set of %s: %v", p.Name, err)
		}
		for _, r := range rows {
			if msg := kinds.LegRefusal(r.Role, r.CoreNodeName); msg != "" {
				lines = append(lines, fmt.Sprintf("routing set of %s: %s row: %s", p.Name, r.Role, msg))
			}
		}
		presets, err := e.db.ListFlowPresets(p.ID, false)
		if err != nil {
			log.Printf("engine: report of saved setups: recipes of %s: %v", p.Name, err)
		}
		for _, fp := range presets {
			cells, err := domain.ParsePresetShape(fp.FlowJSON)
			if err != nil {
				continue // a malformed recipe is refused by its own read
			}
			for _, r := range domain.RefusedPresetLegs(cells, kinds) {
				lines = append(lines, fmt.Sprintf("recipe %s v%d of %s, cell %d: %s: %s",
					fp.Name, fp.Version, p.Name, r.Cell, r.Field, r.Message))
			}
		}
	}
	return lines
}
