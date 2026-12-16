package protocol

import (
	"encoding/json"
	"shingo/protocol/testutil"
	"strings"
	"testing"
	"time"
)

// TestLinesideBucketLevel_RoundTrip pins the wire shape of the lineside
// bucket level: the row's state and level, the window's drains, and no delta,
// reason, style or pair.
func TestLinesideBucketLevel_RoundTrip(t *testing.T) {
	t.Parallel()
	t0 := time.Date(2026, 5, 1, 14, 30, 0, 0, time.UTC)
	for _, tc := range []struct {
		name string
		l    LinesideBucketLevel
	}{
		{
			name: "active_after_drains",
			l: LinesideBucketLevel{
				CoreNodeName: "LOADER-A1", PayloadCode: "PAY-A", State: LinesideBucketActive,
				Qty: 44, Drained: 3, SequenceID: 17, WindowEnd: t0,
			},
		},
		{
			name: "stranded_at_cutover",
			l: LinesideBucketLevel{
				CoreNodeName: "LOADER-B2", PayloadCode: "PAY-B", State: LinesideBucketStranded,
				Qty: 20, SequenceID: 3, WindowEnd: t0,
			},
		},
		{
			name: "row_gone",
			l: LinesideBucketLevel{
				CoreNodeName: "LOADER-B2", PayloadCode: "PAY-B", State: LinesideBucketActive,
				Qty: 0, SequenceID: 42, WindowEnd: t0,
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, err := json.Marshal(tc.l)
			testutil.MustNoErr(t, err, "marshal")
			for _, gone := range []string{`"delta"`, `"reason"`, `"style_id"`, `"pair_key"`, `"net"`} {
				if strings.Contains(string(b), gone) {
					t.Errorf("level carries %s on the wire: %s", gone, string(b))
				}
			}
			var got LinesideBucketLevel
			testutil.MustNoErr(t, json.Unmarshal(b, &got), "unmarshal")
			if got != tc.l {
				t.Errorf("round-trip differs:\ngot:  %+v\nwant: %+v", got, tc.l)
			}
		})
	}
}

// TestInventoryDelta_SubjectsStable pins the subject strings — these
// participate in routing across both modules and renames must come
// with a coordinated migration.
func TestInventoryDelta_SubjectsStable(t *testing.T) {
	t.Parallel()
	if SubjectLinesideBucketLevel != "inventory.lineside_bucket_level" {
		t.Errorf("SubjectLinesideBucketLevel = %q; the wire string is part of Core's HandleData router, do not rename without a migration plan", SubjectLinesideBucketLevel)
	}
}
