//go:build docker

package www

import (
	"net/http"
	"net/url"
	"strconv"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/internal/testdb"
)

// node_delete_parity_test.go — the nodes page's delete door answers like the
// node-group door: an NGRP that active orders still source from is
// refused, in words, and deleting an NGRP tells the Edge its node structure
// changed.
//
// The form door has no force option, so the group door's force cascade is not
// mirrored here: failing the blocked orders is that door's explicit choice.

func TestHandleNodeDelete_NGRPWithActiveOrdersIsRefused(t *testing.T) {
	t.Parallel()
	h, db := testHandlers(t)
	// A bare group — no lane under it — so nothing but the order check stands
	// between the request and the delete.
	grpID, err := db.CreateNodeGroup("GRP-NDEL-BLOCK")
	testutil.MustNoErr(t, err, "create node group")
	testdb.MarkGroup(t, db, grpID)
	blocking := createActiveOrderRefSource(t, db, "ndel-block-1", "line-1", "GRP-NDEL-BLOCK")

	rec := postForm(t, h.handleNodeDelete, "/nodes/delete", url.Values{"id": {strconv.FormatInt(grpID, 10)}})
	if rec.Code != http.StatusConflict {
		t.Fatalf("status: got %d, want 409; body=%s", rec.Code, rec.Body.String())
	}
	if got, want := rec.Body.String(), "1 order waiting to take from GRP-NDEL-BLOCK: let it finish or cancel it, then delete the group.\n"; got != want {
		t.Errorf("refusal = %q, want %q", got, want)
	}
	if _, err := db.GetNode(grpID); err != nil {
		t.Errorf("group was deleted despite 409: %v", err)
	}
	if o := testdb.RequireOrder(t, db, blocking.EdgeUUID); o.Status != "pending" {
		t.Errorf("blocking order status = %q, want pending (untouched)", o.Status)
	}
}

func TestHandleNodeDelete_NGRPNotifiesEdge(t *testing.T) {
	t.Parallel()
	h, db := testHandlers(t)
	grpID, err := db.CreateNodeGroup("GRP-NDEL-NOTIFY")
	testutil.MustNoErr(t, err, "create node group")
	testdb.MarkGroup(t, db, grpID)

	rec := postForm(t, h.handleNodeDelete, "/nodes/delete", url.Values{"id": {strconv.FormatInt(grpID, 10)}})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("status: got %d, want 303; body=%s", rec.Code, rec.Body.String())
	}
	requireOutboxSubject(t, db, protocol.SubjectNodeStructureChanged)
}
