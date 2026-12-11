//go:build docker

package cms_test

import (
	"testing"

	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
	"shingocore/store/cms"
	"shingocore/store/nodes"
)

func TestCoverage_CreateAndListCMSTransactions(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	nodeA := &nodes.Node{Name: "CMS-NODE-A", Enabled: true}
	testutil.MustNoErr(t, nodes.Create(db.DB, nodeA), "create nodeA")
	nodeB := &nodes.Node{Name: "CMS-NODE-B", Enabled: true}
	testutil.MustNoErr(t, nodes.Create(db.DB, nodeB), "create nodeB")
	txns := []*cms.Transaction{
		{NodeID: nodeA.ID, NodeName: "CMS-NODE-A", CatID: "CAT-1", Delta: 5, SourceType: "movement"},
		{NodeID: nodeA.ID, NodeName: "CMS-NODE-A", CatID: "CAT-1", Delta: -2, SourceType: "movement"},
		{NodeID: nodeA.ID, NodeName: "CMS-NODE-A", CatID: "CAT-2", Delta: 7, SourceType: "movement"},
		{NodeID: nodeB.ID, NodeName: "CMS-NODE-B", CatID: "CAT-1", Delta: 3, SourceType: "movement"},
	}
	testutil.MustNoErr(t, cms.Create(db.DB, txns), "Create")
	for i, tx := range txns {
		if tx.ID == 0 {
			t.Errorf("txn[%d].ID not assigned", i)
		}
	}
	got, err := cms.ListByNode(db.DB, nodeA.ID, 10, 0)
	testutil.MustNoErr(t, err, "ListByNode")
	if len(got) != 3 {
		t.Fatalf("nodeA txn count = %d, want 3", len(got))
	}
	if !(got[0].ID > got[1].ID && got[1].ID > got[2].ID) {
		t.Errorf("not in DESC id order")
	}
	for _, r := range got {
		if r.NodeID != nodeA.ID {
			t.Errorf("row NodeID = %d, want %d", r.NodeID, nodeA.ID)
		}
	}
	page1, err := cms.ListByNode(db.DB, nodeA.ID, 2, 0)
	testutil.MustNoErr(t, err, "list page 1")
	if len(page1) != 2 {
		t.Fatalf("page1 len = %d, want 2", len(page1))
	}
	page2, err := cms.ListByNode(db.DB, nodeA.ID, 2, 2)
	testutil.MustNoErr(t, err, "list page 2")
	if len(page2) != 1 {
		t.Fatalf("page2 len = %d, want 1", len(page2))
	}
	if page1[0].ID == page2[0].ID {
		t.Error("page1 and page2 should not overlap")
	}
	all, err := cms.ListAll(db.DB, 10, 0)
	testutil.MustNoErr(t, err, "ListAll")
	if len(all) != 4 {
		t.Errorf("all len = %d, want 4", len(all))
	}
}
