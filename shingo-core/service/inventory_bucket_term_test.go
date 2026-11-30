//go:build docker

package service

import (
	"context"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/store/nodes"
	"shingocore/store/plantclaims"
)

// TestSystemUOPForPayload_BucketArmIsTheActivePilePlusBins pins the bucket
// arm: TotalUOP = BinUOP + the payload's active piles. There is one row per
// (node, part, state), so a re-stamped pile is one active row, and what a
// cutover left is a stranded row of the same payload at the same node, which
// does not count.
func TestSystemUOPForPayload_BucketArmIsTheActivePilePlusBins(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	svc := NewInventoryService(db)
	const payload = "P-SPLIT"

	line := &nodes.Node{Name: "ALN-SPLIT", Enabled: true}
	testutil.MustNoErr(t, db.CreateNode(line), "create node")
	createTestBin(t, db, line.ID, "BIN-SPLIT", payload, 40)
	insertLinesideBucket(t, db, line.Name, protocol.LinesideBucketActive, payload, 20)
	insertLinesideBucket(t, db, line.Name, protocol.LinesideBucketStranded, payload, 100)

	res, err := svc.SystemUOPForPayload(context.Background(), []string{payload})
	testutil.MustNoErr(t, err, "SystemUOPForPayload")
	got := res.Counts[0]
	if got.BinUOP != 40 || got.BucketUOP != 20 || got.TotalUOP != 60 {
		t.Errorf("counts = bins %d buckets %d total %d, want 40 / 20 / 60 (the stranded 100 does not count)",
			got.BinUOP, got.BucketUOP, got.TotalUOP)
	}
}

// TestSystemUOPForPayload_AllowedPayloadKeepsABucketCounted: a pile whose
// part is only in the active claim's allowed_payload_codes counts because it
// is active; the claims seeded here do not enter into it
// (TestSystemUOPForPayload_CountsActivePilesOnly).
func TestSystemUOPForPayload_AllowedPayloadKeepsABucketCounted(t *testing.T) {
	t.Parallel()
	db := testDB(t)
	svc := NewInventoryService(db)
	const (
		node    = "ALN-ALLOWED"
		primary = "P-PRIMARY"
		alt     = "P-ALT"
	)
	testutil.MustNoErr(t, plantclaims.ReplaceProcess(db.DB, "PROC-ALLOWED",
		[]plantclaims.StyleRow{{ProcessID: "PROC-ALLOWED", StyleID: "S-ACTIVE", ConfigGen: 1, IsActive: true}},
		[]plantclaims.ClaimRow{{
			ProcessID: "PROC-ALLOWED", StyleID: "S-ACTIVE", CoreNodeName: node,
			Role: protocol.ClaimRoleConsume, PayloadCode: primary,
			AllowedPayloadCodes: []string{primary, alt},
		}}, 0), "seed plant claims")
	insertLinesideBucket(t, db, node, protocol.LinesideBucketActive, alt, 7)

	res, err := svc.SystemUOPForPayload(context.Background(), []string{alt})
	testutil.MustNoErr(t, err, "SystemUOPForPayload")
	if got := res.Counts[0].BucketUOP; got != 7 {
		t.Errorf("BucketUOP = %d, want 7 (an allowed payload of the active claim is not stranded)", got)
	}
}
