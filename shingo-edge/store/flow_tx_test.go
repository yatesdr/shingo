package store

import (
	"database/sql"
	"errors"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingoedge/domain"
	"shingoedge/store/processes"
)

// seedTxStyle is a process with one style, for the tests that drive the claim
// writers through a transaction (processes.DBTX says why they take one).
func seedTxStyle(t *testing.T, db *DB) (processID, styleID int64) {
	t.Helper()
	var err error
	processID, err = db.CreateProcess("TX-PROC", "", "", "", false)
	testutil.MustNoErr(t, err, "create process")
	styleID, err = db.CreateStyle("TX-STYLE", "", processID)
	testutil.MustNoErr(t, err, "create style")
	return processID, styleID
}

func txClaim(styleID int64, node string) processes.NodeClaimInput {
	return processes.NodeClaimInput{
		StyleID: styleID, CoreNodeName: node, Role: protocol.ClaimRoleProduce, SwapMode: protocol.SwapModeTwoRobot,
		PayloadCode: "P", InboundStaging: "STG", InboundSource: "SRC", OutboundDestination: "DST",
	}
}

// TestFlowTx_ClaimWritesRollBackWithTheTransaction: an upsert and a delete
// issued on the tx are visible inside it and gone after a rollback.
func TestFlowTx_ClaimWritesRollBackWithTheTransaction(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	processID, styleID := seedTxStyle(t, db)
	keptID, err := db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, txClaim(styleID, "KEPT"))
	testutil.MustNoErr(t, err, "seed claim")

	sentinel := errors.New("roll it back")
	err = db.Transaction(func(tx *sql.Tx) error {
		if _, err := processes.UpsertClaim(tx, domain.CoreNodeKinds{}, txClaim(styleID, "NEW")); err != nil {
			return err
		}
		if err := processes.DeleteClaim(tx, keptID); err != nil {
			return err
		}
		inside, err := processes.ListClaims(tx, styleID)
		if err != nil {
			return err
		}
		if len(inside) != 1 || inside[0].CoreNodeName != "NEW" {
			t.Errorf("inside the tx: claims = %v, want just NEW", names(inside))
		}
		if _, err := processes.Get(tx, processID); err != nil {
			return err
		}
		if _, err := processes.GetStyle(tx, styleID); err != nil {
			return err
		}
		if _, err := processes.GetActiveChangeover(tx, processID); !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if _, err := processes.ListRoutingNodes(tx, processID); err != nil {
			return err
		}
		return sentinel
	})
	if !errors.Is(err, sentinel) {
		t.Fatalf("Transaction returned %v, want the sentinel", err)
	}
	after, err := db.ListStyleNodeClaims(styleID)
	testutil.MustNoErr(t, err, "list after rollback")
	if len(after) != 1 || after[0].ID != keptID {
		t.Errorf("after rollback: claims = %v, want just KEPT (id %d) — the writes did not ride the transaction", names(after), keptID)
	}
}

// TestFlowTx_ClaimWritesCommitWithTheTransaction is the other half: on
// commit the same writes are there.
func TestFlowTx_ClaimWritesCommitWithTheTransaction(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	_, styleID := seedTxStyle(t, db)
	err := db.Transaction(func(tx *sql.Tx) error {
		in := txClaim(styleID, "NEW")
		in.Source, in.CalledBy = domain.ClaimSourceHMI, "Press 400"
		_, err := processes.UpsertClaim(tx, domain.CoreNodeKinds{}, in)
		return err
	})
	testutil.MustNoErr(t, err, "Transaction")
	after, err := db.ListStyleNodeClaims(styleID)
	testutil.MustNoErr(t, err, "list after commit")
	if len(after) != 1 || after[0].CoreNodeName != "NEW" || after[0].Source != domain.ClaimSourceHMI {
		t.Errorf("after commit: %+v, want one hmi-stamped NEW claim", after)
	}
}

func names(claims []processes.NodeClaim) []string {
	out := make([]string, 0, len(claims))
	for _, c := range claims {
		out = append(out, c.CoreNodeName)
	}
	return out
}
