package www

import (
	"io/fs"
	"regexp"
	"strings"
	"testing"

	"shingo/protocol/testutil"
)

var (
	// The block's spots, against the group.
	groupPostRe = regexp.MustCompile(
		`node_id:\s*parseInt\(\s*groupRow\.dataset\.groupId\s*,\s*10\s*\)\s*,\s*key:\s*'group_wait_points'`)
	// The legacy per-lane override, against the lane: held beside the group's,
	// so a refactor that unified the two rows onto one id fails here rather
	// than quietly write both properties onto the same node.
	lanePostRe = regexp.MustCompile(
		`node_id:\s*parseInt\(\s*row\.dataset\.laneId\s*,\s*10\s*\)\s*,\s*key:\s*'lane_gate_point'`)
)

// TestGroupWaitPointsPostAgainstTheGroupID pins that the group waiting spots
// are saved against the GROUP's node id. One endpoint takes two kinds of row:
// the per-lane rows post `{node_id: <laneId>, key: lane_gate_point}`, the
// block's row `{node_id: <groupId>, key: group_wait_points}`. Posted against a
// lane id, the block's list still saves, reads back on reload (on the wrong
// node) and gates one aisle while the rest of the block stays ungated. Nothing
// else asserts which id a POST body carries.
//
// MUTATION: post the group row with `parseInt(groupRow.dataset.laneId, 10)` or
// key 'lane_gate_point'. Either fires.
func TestGroupWaitPointsPostAgainstTheGroupID(t *testing.T) {
	t.Parallel()
	body, err := fs.ReadFile(staticFS, "static/pages/nodes-detail.js")
	testutil.MustNoErr(t, err, "read nodes-detail.js")
	js := string(body)

	if !groupPostRe.MatchString(js) {
		t.Error("the block's waiting spots are not posted as {node_id: <groupId>, key: 'group_wait_points'} — " +
			"posting them against a lane id writes the whole block's list onto ONE aisle as a legacy " +
			"override: the save reports success, the value survives a reload, and every other lane in " +
			"the block is silently ungated")
	}
	if !lanePostRe.MatchString(js) {
		t.Error("the per-lane legacy override is not posted as {node_id: <laneId>, key: 'lane_gate_point'} — " +
			"if the two rows have been unified onto one id, one of the two properties is now being " +
			"written to the wrong node")
	}

	// NOT VACUOUS: the section has to still exist. A rename that deleted the
	// group row would otherwise make both patterns above unreachable and this
	// test would pass by finding nothing to check.
	for _, anchor := range []string{"groupWaitRow", "clearGroupWaitPoints", "group-wait-input"} {
		if !strings.Contains(js, anchor) {
			t.Fatalf("nodes-detail.js no longer contains %q — the waiting-spots section has been "+
				"renamed or removed and this test is now checking nothing", anchor)
		}
	}
}
