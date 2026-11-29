// loader_two_stage.go — a two-stage unloader set up as ONE unloader.
//
// Stage 1 pulls the full bin off and leaves the cart bare; stage 2 sets a bin
// back on it (an empty, or a partial with its count) and sends it out, or keeps
// it on its window for the line when it is pulled directly. Underneath they are
// two loaders, and they stay two: stage 1 consume (it takes a bin off), stage 2
// produce (it puts one on). Each runs its own windows on the Edge; the Edge
// tells stage 2 by LoaderInfo.TakesBare, not by its role, and draws its windows
// as an unloader's. What this file adds is the setup and the plumbing between
// them:
//
//   - the link: stage 1's second_stage_loader_id, so the page shows one box.
//   - bare is a property of the cart type (bin_types.bare_of), not of the
//     loader: stage 1's CLEAR stamps each cart's own marker, derived from its
//     type the first time it comes through (bins.EnsureBareMarkerTx). Several
//     cart types through one pair is the default and needs no configuration.
//   - each stage keeps the group Core makes for every loader (loader_group.go),
//     made with the pair and kept in pull mode and with one window too (owner,
//     Q4 of the eighth answers: no exemption). Stage 1's is the one name a
//     press or cell feeding stage 1 picks as its outbound destination; stage
//     2's is where stage 1 sends a cart in direct mode, and the name a line
//     sources a pulled-directly stage's empties from.
//   - where stage 1 sends a cart is DERIVED, never typed (stage1Destination).
//     Pull mode: stage 2 has an inbound source (the wait group), and stage 1
//     sends there, as before; dispatch.PullStage2 moves each cart on into a
//     free stage-2 window. Direct mode: stage 2 has none, and stage 1 sends to
//     stage 2's group.
//   - "pulled directly by the process" on stage 2: its finished carts stay on
//     its windows, in its group, so a line has one name to source its empties
//     from.

package service

import (
	"errors"
	"fmt"
	"log"
	"strings"

	"shingo/protocol"
	"shingocore/store/bins"
	"shingocore/store/loaders"
	"shingocore/store/nodes"
)

// BareMarkerSuffix names the bare marker derived from a carrier type.
const BareMarkerSuffix = bins.BareMarkerSuffix

// ErrWindowInAnotherGroup refuses a new position Core would have to take out of
// the group it already stands in (checkNewPosition): a dedicated loader's home
// or buffer, a stage-1 window, or a stage-2 window stage 1 sends carts into.
// Core stands those in the loader's own group, and a node has one parent:
// taking it would silently pull it out of the group it is in. The words say
// what to do next (owner, R290).
var ErrWindowInAnotherGroup = errors.New("this node is already in another group: take it out of that group, then add it again")

// ErrPulledDirectlyStageOne refuses "pulled directly by the process" on a
// two-stage unloader's stage 1: its carts go on to stage 2, a destination Core
// derives (syncPair), and no process pulls a bare cart. Any other loader takes
// it: the carriers it finishes stay on its windows for the process to pull.
var ErrPulledDirectlyStageOne = errors.New("a two-stage unloader's stage 1 sends its carts on to stage 2: pulled directly is stage 2's setting")

// ErrQuotaBare refuses a bare marker in a loader's carrier mix: the mix says
// which empties to fetch, and no finder hands out a bare cart.
var ErrQuotaBare = errors.New("a bare cart type cannot be in a loader's carrier mix: no empty finder hands out a bare cart")

// stage1Suffix and stage2Suffix name the two halves after the pair.
const (
	stage1Suffix = " · stage 1"
	stage2Suffix = " · stage 2"
)

// TwoStageCreate is CreateTwoStage's argument. Nothing about placement: the
// windows, where fulls come from and where carts go are all set on the box
// afterwards, through the ordinary loader update and add-home doors.
type TwoStageCreate struct {
	Name           string
	AcceptPartials bool
	AutoPush       bool
	// Drains is refused when it names any state: neither half of a pair
	// drains (ErrDrainTwoStage). Taken so the create door says so rather than
	// dropping a box it was sent.
	Drains []protocol.CarrierState
}

// CreateTwoStage creates both stages and the link. Returns the stage-1 and
// stage-2 loader ids.
func (s *LoaderService) CreateTwoStage(in TwoStageCreate) (stage1, stage2 int64, err error) {
	if in.Name == "" {
		return 0, 0, errors.New("name is required")
	}
	if len(in.Drains) > 0 {
		return 0, 0, ErrDrainTwoStage
	}
	for _, suffix := range []string{stage1Suffix, stage2Suffix} {
		if err := s.checkGroupName(nil, in.Name+suffix); err != nil {
			return 0, 0, err
		}
	}
	stage2, err = s.db.CreateLoader(loaders.Loader{
		Name: in.Name + stage2Suffix, Role: loaders.RoleProduce, Layout: loaders.LayoutSharedWindow,
		Replenishment: loaders.ReplenishmentOperator, BoardShowsAllParts: true,
	})
	if err != nil {
		return 0, 0, err
	}
	stage1, err = s.db.CreateLoader(loaders.Loader{
		Name: in.Name + stage1Suffix, Role: loaders.RoleConsume, Layout: loaders.LayoutSharedWindow,
		Replenishment: loaders.ReplenishmentOperator, BoardShowsAllParts: true,
		AcceptPartials: in.AcceptPartials, AutoPush: in.AutoPush, SecondStageLoaderID: &stage2,
	})
	if err != nil {
		if derr := s.db.DeleteLoader(stage2); derr != nil {
			log.Printf("loader_service: two-stage %q: stage 1 failed and stage 2 (%d) could not be archived: %v", in.Name, stage2, derr)
		}
		return 0, 0, err
	}
	// Each stage's group, made with the pair (Q4: kept whatever its windows).
	// A pair whose groups cannot be made is archived, as a half-made one is.
	if err := s.keepLoaderGroups(stage1, makeAlways); err != nil {
		for _, id := range []int64{stage1, stage2} {
			if derr := s.db.DeleteLoader(id); derr != nil {
				log.Printf("loader_service: two-stage %q: its groups failed and loader %d could not be archived: %v", in.Name, id, derr)
			}
		}
		return 0, 0, err
	}
	s.rederive()
	return stage1, stage2, nil
}

// firstStageOf returns the stage-1 loader whose stage 2 is loaderID, or nil.
func (s *LoaderService) firstStageOf(loaderID int64) (*loaders.Loader, error) {
	all, err := s.db.ListLoaders()
	if err != nil {
		return nil, err
	}
	for i := range all {
		if l := all[i]; l.SecondStageLoaderID != nil && *l.SecondStageLoaderID == loaderID {
			return &all[i], nil
		}
	}
	return nil, nil
}

// pairOf returns the pair loaderID belongs to — its stage 1 and stage 2 — or
// nils for a loader that is not half of one.
func (s *LoaderService) pairOf(loaderID int64) (*loaders.Loader, *loaders.Loader, error) {
	cur, err := s.db.GetLoader(loaderID)
	if err != nil || cur == nil {
		return nil, nil, err
	}
	p, err := s.pairFor(cur)
	return p.one, p.two, err
}

// stageSuffix is the suffix that names stage's half of the pair whose stage 1
// is one: stage1Suffix for stage 1 itself, stage2Suffix for its stage 2.
func stageSuffix(one, stage *loaders.Loader) string {
	if stage.ID == one.ID {
		return stage1Suffix
	}
	return stage2Suffix
}

// stageGroupName is the name of the group Core makes for one stage's windows:
// the pair's name (stage 1's, its suffix trimmed) and the stage, so it reads as
// what it is on the nodes page. It names the group; it does not find one
// (groupOf does, by the stage's column).
func stageGroupName(one, stage *loaders.Loader) string {
	return strings.TrimSuffix(one.Name, stage1Suffix) + stageSuffix(one, stage)
}

// renamePairGroups names a pair's groups after the pair again once l, its
// stage 1, is saved under a new name: each group its stage's row names, so the
// rename carries the same groups, never a second empty one
// (TestPairRename_KeepsItsGroup). Nothing when l is the pair's stage 2, whose
// name names no group, or for a name that did not change.
func (s *LoaderService) renamePairGroups(l *loaders.Loader, p loaderPair) error {
	if p.one.ID != l.ID {
		return nil
	}
	one, two := l, p.two
	for _, stage := range []*loaders.Loader{one, two} {
		g := s.groupOf(stage)
		if g == nil || g.Name == stageGroupName(one, stage) {
			continue
		}
		g.Name = stageGroupName(one, stage)
		if err := s.db.UpdateNode(g); err != nil {
			return fmt.Errorf("rename the group %s made for %s: %w", g.Name, one.Name, err)
		}
	}
	return nil
}

// dropGroup deletes a group Core made for the pair, which reparents its windows
// back to the grid (nodes.DeleteGroup) and leaves the row that named it naming
// none (ON DELETE SET NULL). nil is nothing to drop.
func (s *LoaderService) dropGroup(g *nodes.Node, one *loaders.Loader) error {
	if g == nil {
		return nil
	}
	if err := s.db.DeleteNodeGroup(g.ID); err != nil {
		return fmt.Errorf("drop the group %s made for %s: %w", g.Name, one.Name, err)
	}
	return nil
}

// dropStageGroup deletes the group Core made for stage's windows.
func (s *LoaderService) dropStageGroup(one, stage *loaders.Loader) error {
	if err := s.dropGroup(s.groupOf(stage), one); err != nil {
		return err
	}
	stage.GroupNodeID = nil
	return nil
}

// syncPair keeps each stage's group in step with its windows (keepGroup, mk
// saying when one is made: a stage keeps its group in pull mode and with one
// window too, Q4) and derives where stage 1 sends a cart (stage1Destination).
// Stage 1's destination is written before its own group is kept.
func (s *LoaderService) syncPair(p loaderPair, mk groupMake) error {
	one, two := p.one, p.two
	g, in, err := s.keepGroup(two, p, mk)
	if err != nil {
		return err
	}
	dest, err := s.stage1Destination(two, g, in)
	if err != nil {
		return err
	}
	if one.OutboundDest != dest {
		one.OutboundDest = dest
		if err := s.db.UpdateLoader(*one); err != nil {
			return err
		}
	}
	_, _, err = s.keepGroup(one, p, mk)
	return err
}

// stage1Destination is where stage 1 sends a cleared cart, from stage 2 (g its
// group, nil for none; in the windows standing in it):
//
//   - pull mode (stage 2 has an inbound source): that wait group, pulled
//     directly or not, as before (Q4: what stage 1 sends to in pull mode does
//     not change);
//   - direct, a window in stage 2's group: the group, one window or several,
//     pulled directly or not;
//   - direct, no group (a pair made before v193 and not saved since): its one
//     window, as the release before sent to;
//   - otherwise nowhere (the CLEAR refuses, naming it).
func (s *LoaderService) stage1Destination(two *loaders.Loader, g *nodes.Node, in int) (string, error) {
	switch {
	case two.InboundSource != "":
		return two.InboundSource, nil
	case g != nil:
		if in > 0 {
			return g.Name, nil
		}
		return "", nil
	}
	homes, err := s.db.ListLoaderHomes(two.ID)
	if err != nil || len(homes) != 1 {
		return "", err
	}
	n, err := s.db.GetNode(homes[0].PositionNodeID)
	if err != nil {
		return "", fmt.Errorf("stage-2 window %d: %w", homes[0].PositionNodeID, err)
	}
	return n.Name, nil
}

// SyncPairs re-derives every pair at Core's start: each stage's group is kept
// in step and stage 1's destination derived, and no group is made (the plants
// upgrade before anyone saves a loader). A pair that cannot be synced is
// logged and left as it was; the rest still sync. It goes through the
// plant-wide change door after, as every loader write does.
func (s *LoaderService) SyncPairs() {
	all, err := s.db.ListLoaders()
	if err != nil {
		log.Printf("loader_service: sync two-stage pairs: %v", err)
		return
	}
	defer s.FeedsChangedPlantWide()
	for _, l := range all {
		if l.SecondStageLoaderID == nil || l.ArchivedAt != nil {
			continue
		}
		if err := s.keepLoaderGroups(l.ID, keepOnly); err != nil {
			log.Printf("loader_service: sync two-stage %s: %v", l.Name, err)
		}
	}
}

// deletePair archives both stages and drops the groups Core made for the pair,
// which gives their windows back to the grid.
func (s *LoaderService) deletePair(one, two *loaders.Loader) error {
	for _, stage := range []*loaders.Loader{two, one} {
		if err := s.dropStageGroup(one, stage); err != nil {
			return err
		}
	}
	if err := s.db.DeleteLoader(one.ID); err != nil {
		return err
	}
	if err := s.db.DeleteLoader(two.ID); err != nil {
		return fmt.Errorf("archive stage 2 of loader %d: %w", one.ID, err)
	}
	return nil
}

// StageOneAt reports whether nodeID is a window of a stage 1, and where that
// stage 1 sends a cleared cart ("" = nowhere yet). The CLEAR asks it before
// clearing: a stage-1 CLEAR stamps the cart's marker, and one with nowhere to
// send the cart is refused before anything is written.
func (s *LoaderService) StageOneAt(nodeID int64) (bool, string, error) {
	h, err := s.db.GetLoaderHomeByPositionNode(nodeID)
	if err != nil || h == nil {
		return false, "", err
	}
	l, err := s.db.GetLoader(h.LoaderID)
	if err != nil || l == nil || l.ArchivedAt != nil || l.SecondStageLoaderID == nil {
		return false, "", err
	}
	return true, l.OutboundDest, nil
}
