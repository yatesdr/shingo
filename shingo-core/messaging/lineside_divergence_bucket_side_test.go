//go:build docker

package messaging

import (
	"fmt"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
)

// plantCoreBucket writes one lineside_buckets row at the rig's seat.
func (r *divergenceRig) plantCoreBucket(station string, state protocol.LinesideBucketState, payload string, qty int) {
	r.t.Helper()
	_, err := r.db.Exec(`INSERT INTO lineside_buckets (station_uid, core_node_name, payload_code, state, qty)
		VALUES ($1, $2, $3, $4, $5)`, station, r.seat.Name, payload, string(state), qty)
	testutil.MustNoErr(r.t, err, "plant core bucket")
}

func bucketRow(node, payload string, qty int) string {
	return fmt.Sprintf(`{"core_node_name":%q,"payload_code":%q,"bin_count":0,"bin_uop":0,"bucket_qty":%d}`, node, payload, qty)
}

// TestLinesideDivergence_BucketArmComparesTheActivePileAndIgnoresClaims pins
// that the bucket arm compares Core's active pile and ignores the claims.
// Core's side of a (seat, part) is its active row: the fixture's pile is one
// active row of 40, and a stranded 10 of the same part beside it is not
// compared (the Edge's report carries active piles only). A part the seat's
// active style does not consume (PART-B) is an active pile and is compared.
func TestLinesideDivergence_BucketArmComparesTheActivePileAndIgnoresClaims(t *testing.T) {
	t.Parallel()
	r := newDivergenceRig(t, "BKTSUM")
	r.plantCoreBucket(r.station, protocol.LinesideBucketActive, "PART-A", 40)
	r.plantCoreBucket(r.station, protocol.LinesideBucketStranded, "PART-A", 10)
	r.plantCoreBucket(r.station, protocol.LinesideBucketActive, "PART-B", 25)

	r.report(bucketRow(r.seat.Name, "PART-A", 40), bucketRow(r.seat.Name, "PART-B", 25))
	if open := r.open(); len(open) != 0 {
		t.Errorf("open divergences = %+v, want none: PART-A active 40 and PART-B 25 both agree", open)
	}

	r.report(bucketRow(r.seat.Name, "PART-A", 40), bucketRow(r.seat.Name, "PART-B", 20))
	r.wantOne("bucket", 0, 20, 25)
}

// TestLinesideDivergence_BucketArmReadsThePileWhoeverLastSentIt pins that the
// bucket arm reads the pile whoever last sent it: Core's mirror row is a fact
// about the node, its station only the last reporter, so a row another station
// last sent compares at its qty.
//
// Scar: the arm read only the reporting station's rows, so another station's
// row compared as 0 and 40 against 0 opened a divergence.
func TestLinesideDivergence_BucketArmReadsThePileWhoeverLastSentIt(t *testing.T) {
	t.Parallel()
	r := newDivergenceRig(t, "BKTSTN")
	r.plantCoreBucket("stn-some-other-edge", protocol.LinesideBucketActive, "PART-A", 40)

	r.report(bucketRow(r.seat.Name, "PART-A", 40))
	if open := r.open(); len(open) != 0 {
		t.Errorf("open divergences = %+v, want none: the pile reads 40 whichever station last sent it", open)
	}
}
