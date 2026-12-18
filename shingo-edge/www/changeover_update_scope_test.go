package www

import (
	"encoding/json"
	"os"
	"regexp"
	"testing"

	"shingo/protocol/testutil"
)

// TestChangeoverUpdate_NamesItsProcess holds every changeover-update the
// station handlers broadcast to naming the process it happened on: a station
// refetches on it only when it draws that process (operator-state.js
// eventConcerns), so an emit site that names none would refresh every station
// on the Edge. The start broadcasts the changeover row, which carries
// process_id; every other site goes through changeoverAction, the engine's
// (EventChangeoverChanged, forwarded in sse.go) with its event's process.
func TestChangeoverUpdate_NamesItsProcess(t *testing.T) {
	t.Parallel()
	var src []byte
	for _, f := range []string{"handlers_operator_changeover.go", "sse.go"} {
		b, err := os.ReadFile(f)
		testutil.MustNoErr(t, err, "read "+f)
		src = append(src, b...)
	}
	sites := regexp.MustCompile(`SSEEvent\{Type: "changeover-update", Data: ([^}]*\))?([^}]*)\}`).FindAllStringSubmatch(string(src), -1)
	if len(sites) < 7 { // the door's six emit sites and the engine's
		t.Fatalf("found %d changeover-update emit sites; the pattern has stopped seeing them", len(sites))
	}
	named := regexp.MustCompile(`^changeoverAction\(("[a-z-]+", processID|p\.Action, p\.ProcessID)\)$`)
	for _, s := range sites {
		data := s[1] + s[2]
		if data != "co" && !named.MatchString(data) {
			t.Errorf("a changeover-update carries %q, which names no process", data)
		}
	}
	raw, err := json.Marshal(changeoverAction("release", 42))
	testutil.MustNoErr(t, err, "marshal")
	if string(raw) != `{"action":"release","process_id":42}` {
		t.Errorf("changeoverAction = %s", raw)
	}
}
