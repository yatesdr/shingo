package store

import (
	"bytes"
	"flag"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingo/shared/saverules"
	"shingoedge/domain"
	"shingoedge/store/processes"
)

var updateSaveRules = flag.Bool("update-save-rules", false,
	"rewrite the Edge's columns of shared/saverules/golden.json from the claim save")

// saveRulesPath is the shared golden, from this package's directory.
var saveRulesPath = filepath.Join("..", "..", "shared", "saverules", "golden.json")

// saveRulesKinds is the golden's plant as Core's node list, held the way the
// engine holds it (Engine.SetCoreNodes): every node by its bare name, a group
// as an NGRP node with its members in the group map, plant-wide. A loader home
// is a node like any other here: the save asks nothing about loaders where
// Core picks (claimrules.CorePicks).
func saveRulesKinds(t *testing.T, nodes []saverules.Node) domain.CoreNodeKinds {
	t.Helper()
	known := map[string]protocol.NodeInfo{}
	groups := map[string][]string{}
	for _, n := range nodes {
		switch n.Kind {
		case saverules.KindSpot:
			known[n.Name] = protocol.NodeInfo{Name: n.Name}
		case saverules.KindGroup:
			known[n.Name] = protocol.NodeInfo{Name: n.Name, NodeType: protocol.NodeClassNGRP}
		case saverules.KindMember:
			known[n.Name] = protocol.NodeInfo{Name: n.Name}
			groups[n.Group] = append(groups[n.Group], n.Name)
		default:
			t.Fatalf("golden node %s is a %q, which this test does not put in Core's node list: map the kind here", n.Name, n.Kind)
		}
	}
	kinds := domain.CoreNodeKindsOf(known, groups, true)
	// The save refuses nothing on a node's kind when it has heard no list, so
	// a list that came out empty would render every kind rule as ok.
	if kinds.Empty() {
		t.Fatal("the golden's plant gave the save an empty node list; nothing would be refused on a node's kind")
	}
	return kinds
}

// saveRulesInput is a case's claim as the save is sent it, under the row's
// type, on the test's style, with a part.
func saveRulesInput(styleID int64, mode string, c saverules.Claim) processes.NodeClaimInput {
	in := processes.NodeClaimInput{
		StyleID: styleID, CoreNodeName: c.CoreNode, Role: protocol.ClaimRole(c.Role),
		SwapMode: protocol.SwapMode(mode), PayloadCode: "PL",
		InboundStaging: c.InboundStaging, OutboundStaging: c.OutboundStaging,
		InboundSource: c.InboundSource, OutboundDestination: c.OutboundDestination,
		PairedCoreNode: c.PairedCoreNode, PartialDestination: c.PartialDestination,
	}
	if c.KeepStagedNode != "" {
		spot := c.KeepStagedNode
		in.KeepStagedNode = &spot
	}
	if c.RefillBy != "" {
		by := protocol.RefillBy(c.RefillBy)
		in.RefillBy = &by
	}
	if len(c.ChangeoverEvacNodes) > 0 {
		marks := slices.Clone(c.ChangeoverEvacNodes)
		in.ChangeoverEvacNodes = &marks
	}
	if c.ChangeoverCarryoverDisposition != "" {
		in.ChangeoverCarryoverDisposition = domain.Ptr(domain.CarryoverDisposition(c.ChangeoverCarryoverDisposition))
	}
	return in
}

// edgeSaveAnswers is the save's answer at its two doors. The API's is
// ValidateNodeClaim's errors, by the field each names (its warnings save). The
// store's is UpsertClaimChecked's, the write UpsertStyleNodeClaim makes, on a
// transaction rolled back after, so every case is a first write: its refusal
// is a sentence, read for the fields it names.
func edgeSaveAnswers(t *testing.T, db *DB, kinds domain.CoreNodeKinds, in processes.NodeClaimInput) (api, store string) {
	t.Helper()
	var fields []string
	for _, f := range domain.ValidateNodeClaim(in, domain.ClaimNodeContext{Kinds: kinds}) {
		if f.Severity == domain.SeverityError {
			fields = append(fields, f.Field)
		}
	}
	api = saverules.Answer(len(fields) > 0, fields)

	tx, err := db.Begin()
	testutil.MustNoErr(t, err, "")
	defer func() { _ = tx.Rollback() }()
	if _, _, err := processes.UpsertClaimChecked(tx, kinds, in); err != nil {
		return api, saverules.Answer(true, saverules.FieldsNamed(err.Error()))
	}
	return api, saverules.OK
}

// TestSaveRules_TheEdgesColumns is the Edge's half of the shared save-rules
// golden (shared/saverules): every swap type against every case, through the
// claim save, holds the file's edge_api and edge_store columns. Core's half,
// beside it in the file, is shingo-core/plantspec TestSaveRules_CoresColumn.
func TestSaveRules_TheEdgesColumns(t *testing.T) {
	t.Parallel()
	file, err := saverules.Load()
	testutil.MustNoErr(t, err, "")
	db := coverageDB(t)
	_, sid := seedProcessStyle(t, db, "SAVE-RULES", "SAVE-RULES")
	kinds := saveRulesKinds(t, file.Nodes)
	got := file.Rendered(func(r *saverules.Row, c saverules.Case) {
		r.EdgeAPI, r.EdgeStore = edgeSaveAnswers(t, db, kinds, saveRulesInput(sid, r.Mode, c.Claim))
	})
	b, err := got.Marshal()
	testutil.MustNoErr(t, err, "")
	if *updateSaveRules {
		testutil.MustNoErr(t, os.WriteFile(saveRulesPath, b, 0o644), "")
		return
	}
	if bytes.Equal(b, saverules.Raw()) {
		return
	}
	moved := saverules.Moved(file, got, saverules.ColumnEdgeAPI, saverules.ColumnEdgeStore)
	if len(moved) == 0 {
		moved = []string{"no answer moved: the file is not in its one form (saverules.Golden.Marshal)"}
	}
	t.Fatalf("shared/saverules/golden.json does not hold the Edge's claim save:\n  %s\n"+
		"A moved answer is a change to what a plant may save. Regenerate the Edge's columns and read each moved "+
		"row's core column beside it; a new disagreement with Core is named in the commit:\n"+
		"  cd shingo-edge && go test ./store/ -run TestSaveRules_TheEdgesColumns -update-save-rules",
		strings.Join(moved, "\n  "))
}
