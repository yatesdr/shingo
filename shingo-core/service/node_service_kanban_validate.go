package service

import (
	"database/sql"
	"fmt"
	"strings"

	"shingocore/domain"
	"shingocore/kanban"
	"shingocore/store"
	"shingocore/store/loaders"
)

// Save-time rules for a kanban: one function, evaluated against the whole
// post-state and called by every endpoint that changes any part of the
// configuration, since most rules are about how the parts agree (a level whose
// carrier type no child accepts, a Σwant past the positions, a level on an
// unloader's outbound with nowhere to spill). A refusal ("this cannot work")
// blocks the save and names the setting; a warning ("probably not what you
// meant") rides back with a successful save, since a plant can be in that
// state mid-configuration. Every message names the thing: "45x58x32 is
// allowed at none of GRP-PRESS-A's positions", not "level refused".

// KanbanCheck is what the rules found: what stops the save, and what
// the operator should see anyway.
type KanbanCheck struct {
	Refusals []string `json:"refusals,omitempty"`
	Warnings []string `json:"warnings,omitempty"`
}

// Err returns the refusals as one error, or nil if there were none.
func (c KanbanCheck) Err() error {
	if len(c.Refusals) == 0 {
		return nil
	}
	return fmt.Errorf("%s", strings.Join(c.Refusals, "; "))
}

// kanbanReads is every read the kanban rules take: *store.DB for the stored
// state, store.KanbanTxReads for a caller's transaction (ValidateKanbanTx).
type kanbanReads interface {
	GetNode(id int64) (*domain.Node, error)
	ListKanbanSlots(groupNodeID int64) ([]*domain.Node, error)
	GetEffectiveBinTypes(nodeID int64) ([]*domain.BinType, error)
	ListBinTypesForNode(nodeID int64) ([]*domain.BinType, error)
	GetKanban(nodeID int64) (*store.Kanban, error)
	ListDeclaredLevels(groupNodeID int64) ([]store.KanbanLevel, error)
	ListBinTypes() ([]*domain.BinType, error)
	ListLoaders() ([]loaders.Loader, error)
	KanbansLevellingAFamilyOn(kanbanNodeID int64, types, supports []int64) ([]store.KanbanFamilyClash, error)
}

// typesAllowedSomewhere is which carrier types some enabled slot will accept, read
// through the SAME predicate the resolver uses: an empty effective set means "no
// restriction", so it accepts everything. Copying that rule rather than sharing it is
// how a config screen ends up refusing what the floor would have allowed. Pins:
// TestKanban_RefusesLevelNoChildAccepts, TestKanban_UnrestrictedChildAcceptsAnyLevel,
// TestKanban_ALaneKanbansLevelCheck.
func typesAllowedSomewhere(r kanbanReads, slots []*domain.Node, levels []store.KanbanLevel) (map[int64]bool, error) {
	allowed := map[int64]bool{}
	for _, c := range slots {
		if !c.Enabled {
			continue
		}
		bts, err := r.GetEffectiveBinTypes(c.ID)
		if err != nil {
			return nil, fmt.Errorf("read allowed bins at %s: %w", c.Name, err)
		}
		if len(bts) == 0 {
			// Unrestricted: this slot takes any carrier, so every declared type
			// has a home and there is nothing left to check.
			for _, l := range levels {
				allowed[l.BinTypeID] = true
			}
			continue
		}
		for _, bt := range bts {
			allowed[bt.ID] = true
		}
	}
	return allowed, nil
}

// ValidateKanban runs every save-time rule against the configuration a
// save would leave behind.
//
// The error return is for READ failures — a database that could not answer. It
// is deliberately distinct from a refusal: "the rules say no" and "we could not
// find out" must never collapse into one another, because collapsing them either
// blocks saves during a blip or, far worse, lets a save through on the strength
// of a query that failed.
func (s *NodeService) ValidateKanban(cfg KanbanConfig) (KanbanCheck, error) {
	return validateKanban(s.db, cfg)
}

// ValidateKanbanTx is ValidateKanban with every read sent through tx, so a write
// can ask the rules about the state it has made before it commits (the group
// layout write's check). The same rules, the same words.
// PIN: TestValidateKanbanTx_JudgesTheTransactionsLayout
func (s *NodeService) ValidateKanbanTx(tx *sql.Tx, cfg KanbanConfig) (KanbanCheck, error) {
	return validateKanban(store.KanbanReadsIn(tx), cfg)
}

func validateKanban(r kanbanReads, cfg KanbanConfig) (KanbanCheck, error) {
	var chk KanbanCheck
	refuse := func(f string, a ...any) { chk.Refusals = append(chk.Refusals, fmt.Sprintf(f, a...)) }
	warn := func(f string, a ...any) { chk.Warnings = append(chk.Warnings, fmt.Sprintf(f, a...)) }

	group, err := r.GetNode(cfg.GroupNodeID)
	if err != nil {
		return chk, fmt.Errorf("read group %d: %w", cfg.GroupNodeID, err)
	}
	groupName := group.Name

	// ── Supports need a station, or the orders run unseen ────────────────────
	// projectOrder no-ops on a blank StationID, so a top-up minted without one
	// would run on the floor and show on no board, which nothing downstream
	// detects. A kanban with no supports is refilled by others and needs none.
	if len(cfg.Supports) > 0 && strings.TrimSpace(cfg.MaintenanceStation) == "" {
		refuse("%s has no station for its top-up orders — without one they would run on the floor and show on no board",
			groupName)
	}

	// ── Sources ──────────────────────────────────────────────────────────────
	if msg := sourceWarnings(r, cfg, groupName, refuse); msg != nil {
		chk.Warnings = append(chk.Warnings, msg...)
	}

	// ── Level rows ───────────────────────────────────────────────────────────
	// A level may stand in a lane: the slots are the kanban's own positions and
	// its lanes' slots.
	slots, err := r.ListKanbanSlots(cfg.GroupNodeID)
	if err != nil {
		return chk, fmt.Errorf("read slots of %s: %w", groupName, err)
	}
	allowedSomewhere, err := typesAllowedSomewhere(r, slots, cfg.Levels)
	if err != nil {
		return chk, err
	}

	for _, l := range cfg.Levels {

		// A declared level nothing can hold is a permanent, silent shortfall:
		// the keeper would ask forever and every placement would be refused.
		if len(slots) > 0 && !allowedSomewhere[l.BinTypeID] {
			refuse("%s is allowed at none of %s's enabled positions, so a level of it could never be held",
				l.BinTypeCode, groupName)
		}
	}

	if err := familyRefusal(r, cfg, refuse); err != nil {
		return chk, err
	}

	// ── An unloader's outbound, and where its repayments can go ──────────────
	feeding, err := unloadersSendingTo(r, groupName)
	if err != nil {
		return chk, err
	}
	repay, err := repaymentWarnings(r, cfg, groupName, len(feeding) > 0)
	if err != nil {
		return chk, err
	}
	chk.Warnings = append(chk.Warnings, repay...)

	// ── Untyped supported positions ──────────────────────────────────────────
	// A warning: a data gap, not a contradiction. Typing a press's empty pull
	// from its position's allowed bins is how the pull stops being type-blind,
	// so a position with no node_bin_types row keeps it blind.
	var untyped []string
	for _, sup := range cfg.Supports {
		bts, err := r.ListBinTypesForNode(sup.ProcessNodeID)
		if err != nil {
			return chk, fmt.Errorf("read allowed bins at %s: %w", sup.ProcessNodeName, err)
		}
		if len(bts) == 0 {
			untyped = append(untyped, sup.ProcessNodeName)
		}
	}
	if len(untyped) > 0 {
		warn("no carrier types are set on %s — an empty pull to %s cannot be typed from the position",
			strings.Join(untyped, ", "), plural(len(untyped), "it", "them"))
	}

	return chk, nil
}

// sourceWarnings judges a kanban's sources: a source is not the kanban and is
// listed once (refuse), and a lineside kanban's keeper never takes from another
// kanban that has supports of its own, which is said here and never refused.
func sourceWarnings(r kanbanReads, cfg KanbanConfig, groupName string, refuse func(string, ...any)) []string {
	var warnings []string
	seen := make(map[int64]bool, len(cfg.Sources))
	for _, src := range cfg.Sources {
		if src.SourceNodeID == cfg.GroupNodeID {
			refuse("%s cannot source from itself", groupName)
			continue
		}
		if seen[src.SourceNodeID] {
			refuse("%s is listed twice in the sources of %s", src.SourceNodeName, groupName)
			continue
		}
		seen[src.SourceNodeID] = true
		if len(cfg.Supports) == 0 {
			continue
		}
		k, err := r.GetKanban(src.SourceNodeID)
		if err == nil && k != nil && k.HasSupports {
			warnings = append(warnings, fmt.Sprintf("%s has supports of its own, so the keeper of %s never takes from it",
				src.SourceNodeName, groupName))
		}
	}
	return warnings
}

// unloadersSendingTo names the live unloaders whose outbound is the group.
func unloadersSendingTo(r kanbanReads, groupName string) ([]string, error) {
	all, err := r.ListLoaders()
	if err != nil {
		return nil, fmt.Errorf("read loaders sending to %s: %w", groupName, err)
	}
	// A two-stage unloader's stage 2 is produce and sends its carts out as
	// empties all the same (loaders.ActsAsUnloaderSQL), so it counts.
	secondStage := map[int64]bool{}
	for _, l := range all {
		if l.SecondStageLoaderID != nil {
			secondStage[*l.SecondStageLoaderID] = true
		}
	}
	var feeding []string
	for _, l := range all {
		if (l.Role == loaders.RoleConsume || secondStage[l.ID]) && l.OutboundDest == groupName {
			feeding = append(feeding, l.Name)
		}
	}
	return feeding, nil
}

// repaymentWarnings says what the chooser cannot do for each type the kanban declares
// (plan.Planner.ChoosePush). Words, never refusals: a plant can want any of it.
//
//   - A source that declares no level of the type is short of nothing, so a cart of it never
//     repays that source. Sources of another family say nothing of the type and are left out:
//     a 32 x 30 zone is no lender of a 45 x 48 cart. A source with no level at all can hold any
//     family, so it is on every type's.
//   - A type with no source of its family: a cart of it, with no slot left here, waits on its
//     window. Said of a kanban a process draws from or an unloader sends to; one with neither
//     (a zone that only lends) has nothing to say.
//
// PIN: TestKanbanSave_WhatTheChooserCannotRepay
func repaymentWarnings(r kanbanReads, cfg KanbanConfig, groupName string, feeding bool) ([]string, error) {
	if len(cfg.Levels) == 0 {
		return nil, nil
	}
	types, err := r.ListBinTypes()
	if err != nil {
		return nil, fmt.Errorf("read bin types for %s: %w", groupName, err)
	}
	family := make(map[string]int64, len(types))
	for _, t := range types {
		family[t.Code] = t.FamilyID
	}
	sourceLevels := make([][]store.KanbanLevel, len(cfg.Sources))
	for i, src := range cfg.Sources {
		if sourceLevels[i], err = r.ListDeclaredLevels(src.SourceNodeID); err != nil {
			return nil, fmt.Errorf("read levels of source %s: %w", src.SourceNodeName, err)
		}
	}
	var out []string
	for _, l := range cfg.Levels {
		routed := false
		for i, src := range cfg.Sources {
			declares, ofFamily := false, len(sourceLevels[i]) == 0
			for _, sl := range sourceLevels[i] {
				declares = declares || sl.BinTypeID == l.BinTypeID
				ofFamily = ofFamily || kanban.SameFamily(family[l.BinTypeCode], family[sl.BinTypeCode])
			}
			if declares {
				routed = true
				continue
			}
			if ofFamily {
				routed = true
				out = append(out, fmt.Sprintf("%s declares no level for %s — a cart of it never repays that source",
					src.SourceNodeName, l.BinTypeCode))
			}
		}
		if !routed && len(cfg.Sources) > 0 && (feeding || len(cfg.Supports) > 0) {
			out = append(out, fmt.Sprintf("%s declares %s with no source of its family — with no slot left here a cart of it waits on its window",
				groupName, l.BinTypeCode))
		}
	}
	return out, nil
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}
