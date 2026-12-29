package www

import (
	"io/fs"
	"regexp"
	"strings"
	"testing"

	"shingo/protocol/testutil"
)

// The group's waiting spots ride the layout door's body beside the group id.
var groupLayoutPostRe = regexp.MustCompile(
	`group_id:\s*G\.id\s*,\s*was:\s*G\.version\s*,\s*direct:\s*d\.direct\s*,[\s\S]{0,200}?wait_points:\s*d\.wait_points`)

// TestGroupWaitPointsPostAgainstTheGroupID pins that a group's waiting spots
// are saved against the GROUP: the group pop-up (nodes-group.js saveLayout)
// posts them in the layout door's body, {group_id: <the group>, was, direct,
// lanes, wait_points}, so the spots and the layout they belong to are one
// write against one group. The comma box that posted them through
// properties/set (group_wait_points), and the per-lane override rows
// (lane_gate_point), are gone from the screen.
//
// MUTATION: post the layout with another id than G.id, or drop wait_points
// from its body. Either fires.
func TestGroupWaitPointsPostAgainstTheGroupID(t *testing.T) {
	t.Parallel()
	body, err := fs.ReadFile(staticFS, "static/pages/nodes-group.js")
	testutil.MustNoErr(t, err, "read nodes-group.js")
	js := string(body)

	if !groupLayoutPostRe.MatchString(js) {
		t.Error("the group's waiting spots are not posted in the layout door's body as {group_id: G.id, was, " +
			"direct, lanes, wait_points} - posted against another id, or apart from the layout, they gate " +
			"the wrong aisles or none")
	}
	if strings.Contains(js, "group_wait_points") || strings.Contains(js, "lane_gate_point") {
		t.Error("nodes-group.js names group_wait_points or lane_gate_point - the waiting spots are the layout " +
			"door's, not a property written beside it")
	}

	// NOT VACUOUS: the door has to still exist. A rename that deleted it would
	// otherwise make the pattern above unreachable.
	for _, anchor := range []string{"async function saveLayout", "'/api/nodegroup/layout'"} {
		if !strings.Contains(js, anchor) {
			t.Fatalf("nodes-group.js no longer contains %q - the layout door has been renamed or removed and "+
				"this test is now checking nothing", anchor)
		}
	}
}

// TestGroupSettingLabelsAreThePopUps pins that a part-way settings save names
// each setting by the group pop-up's label for it (settingLabels against
// nodes-group.js's fld labels), and that every setting the save writes as a
// node property has one: a key with none would be said as " setting".
//
// MUTATION: rename a label on either side, or drop one from settingLabels.
// Either fires.
func TestGroupSettingLabelsAreThePopUps(t *testing.T) {
	t.Parallel()
	body, err := fs.ReadFile(staticFS, "static/pages/nodes-group.js")
	testutil.MustNoErr(t, err, "read nodes-group.js")
	js := string(body)
	v := "x"
	every := (groupSettingsReq{RetrieveAlgorithm: &v, StoreAlgorithm: &v, ResolveAround: &v}).properties()
	for key := range every {
		label := settingLabels[key]
		if label == "" {
			t.Errorf("the settings save writes %s with no label in settingLabels - a part-way answer would name it as \" setting\"", key)
			continue
		}
		if !strings.Contains(js, "fld('"+label+"'") {
			t.Errorf("settingLabels says %s is %q, which nodes-group.js draws no field for - the answer would name a setting the screen does not show", key, label)
		}
	}
	if len(every) == 0 {
		t.Fatal("groupSettingsReq.properties lists no setting - this test checks nothing")
	}
}
