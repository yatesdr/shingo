package www

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
)

// The vendor→Core state mapping happens once, server-side
// (handlers_missions.go); the two tests below keep a second copy from growing
// in mission-detail.js, as order_status_js_drift_test.go does for the Edge HMI.

var missionDetailJS = filepath.Join("static", "pages", "mission-detail.js")

// TestMissionDetailStageClassIsTheStatusSet pins the stage table's class map
// to the protocol status enum, in both directions, and the four classes to
// their labels and colours. Every key must be a real status: the page decides
// a span's class and its "terminal" end row by looking a status up here. And
// the set must be whole: every non-terminal status has a key and no terminal
// status does, else a status added to protocol/ without a class would read as
// terminal and end the order's life at the first row that held it.
func TestMissionDetailStageClassIsTheStatusSet(t *testing.T) {
	src := readMissionDetailJS(t)

	block := captureBetween(t, src, "var STAGE_CLASS = {", "};")
	keys := regexp.MustCompile(`'([a-z_]+)'\s*:\s*'(waiting|moving|held|confirm)'`).FindAllStringSubmatch(block, -1)
	if len(keys) == 0 {
		t.Fatalf("%s: found no keys in STAGE_CLASS — has the table been renamed?", missionDetailJS)
	}
	if n := strings.Count(block, ":"); n != len(keys) {
		t.Errorf("STAGE_CLASS has %d entries but %d map to waiting|moving|held|confirm — a class outside the bar's four", n, len(keys))
	}

	classed := map[string]bool{}
	for _, m := range keys {
		classed[m[1]] = true
	}

	// Delivered is "waiting for confirm": no robot is on the order after
	// delivery, so it is not held.
	if !regexp.MustCompile(`'delivered'\s*:\s*'confirm'`).MatchString(block) {
		t.Errorf("STAGE_CLASS: delivered must be 'confirm' (waiting for confirm), not held — no robot is on a delivered order")
	}

	// Every class the map uses has a legend label and a bar colour; a class
	// without either draws an unlabelled or invisible segment.
	labels := captureBetween(t, src, "var CLASS_LABEL = {", "};")
	css, err := os.ReadFile(filepath.Join("static", "style.css"))
	testutil.MustNoErr(t, err, "read style.css")
	for _, m := range keys {
		cls := m[2]
		if !strings.Contains(labels, cls+":") {
			t.Errorf("CLASS_LABEL has no label for class %q", cls)
		}
		if !strings.Contains(string(css), ".mission-stages .stage-"+cls+" {") {
			t.Errorf("style.css has no .mission-stages .stage-%s rule — the segment would not draw", cls)
		}
	}
	for _, s := range protocol.AllStatuses() {
		switch {
		case protocol.IsTerminal(s) && classed[string(s)]:
			t.Errorf("STAGE_CLASS classes terminal status %q — a terminal status ends the order's life, it does not occupy it", s)
		case !protocol.IsTerminal(s) && !classed[string(s)]:
			t.Errorf("STAGE_CLASS has no class for non-terminal status %q — the page would read it as terminal "+
				"and end the order there", s)
		}
		delete(classed, string(s))
	}
	for k := range classed {
		t.Errorf("STAGE_CLASS key %q is not a protocol status (protocol.AllStatuses: %v)", k, protocol.AllStatuses())
	}
}

// TestMissionDetailCarriesNoVendorStateMap fails if the page translates vendor
// states: a ban on the VALUES, not on a function name, since a second copy of
// the mapping anywhere on the page is the defect and a rename would sidestep a
// name check. STOPPED is exempt by name: missionWasStopped asks what the FLEET
// did, so the vendor's own word is right there; any OTHER vendor state in this
// file is a new second mapper.
//
// Scar: mission-detail.js carried its own copy of the vendor→Core mapping and
// drifted from fleet.Backend.MapState in three places; FAILED read as "failed"
// where Core says FAULTED, so the page reported dead a mission Core still
// expected back (faulted is non-terminal, its recovery timer running).
func TestMissionDetailCarriesNoVendorStateMap(t *testing.T) {
	src := readMissionDetailJS(t)

	// Vendor order states, from fleet/seerrds/mappers.go's switch. STOPPED is
	// omitted — see the doc comment.
	for _, vendorState := range []string{"CREATED", "TOBEDISPATCHED", "RUNNING", "WAITING", "FINISHED", "FAILED"} {
		if strings.Contains(src, "'"+vendorState+"'") || strings.Contains(src, `"`+vendorState+`"`) {
			t.Errorf("%s references vendor state %q. The vendor→Core mapping belongs to "+
				"fleet.Backend.MapState and is applied server-side in handlers_missions.go; a copy here "+
				"is the drift that reported faulted missions as failed.", missionDetailJS, vendorState)
		}
	}
}

func readMissionDetailJS(t *testing.T) string {
	t.Helper()
	body, err := os.ReadFile(missionDetailJS)
	if err != nil {
		t.Fatalf("read %s: %v", missionDetailJS, err)
	}
	return string(body)
}

// captureBetween returns the text between the first open marker and the next
// close marker after it. Fails loudly rather than returning "" so a renamed
// marker is a red test instead of a vacuously passing one.
func captureBetween(t *testing.T, src, open, closeMark string) string {
	t.Helper()
	_, rest, found := strings.Cut(src, open)
	if !found {
		t.Fatalf("%s: marker %q not found — the test can no longer see what it claims to check", missionDetailJS, open)
	}
	body, _, found := strings.Cut(rest, closeMark)
	if !found {
		t.Fatalf("%s: no %q after %q", missionDetailJS, closeMark, open)
	}
	return body
}
