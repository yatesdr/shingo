package www

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestFleetMessagesAreRenderedAsMessages asserts that every page rendering the
// fleet's errors, warnings and notices reads the fields off them
// ({code, desc, times, timestamp}) rather than stringifying the object. It
// cannot see whether the wording matches, only that the fields are read; the
// wording rule is the comment at orders.js's fleetMessages.
//
// Scar: orders.js escaped each message object, printing "[object Object]" for
// every vendor refusal, while mission-detail.js read the fields: a move the
// fleet stopped two seconds after dispatch read "[object Object]" on the board,
// and its "Cannot find path" code was found only by reading the database.
func TestFleetMessagesAreRenderedAsMessages(t *testing.T) {
	t.Parallel()

	// The pages that consume a fleet message array. A new one that does must be
	// added here — which is the prompt to go and look at how it renders them.
	pages := []string{
		"static/pages/orders.js",
		"static/pages/mission-detail.js",
	}

	for _, rel := range pages {
		body, err := os.ReadFile(filepath.Clean(rel))
		if err != nil {
			t.Errorf("read %s: %v — if the page moved, say where", rel, err)
			continue
		}
		src := string(body)

		// The defect verbatim: escaping or interpolating the whole object.
		if strings.Contains(src, "map(escapeHtml)") {
			t.Errorf("%s stringifies a fleet message object with escapeHtml.\n\n"+
				"These are {code, desc, times, timestamp}; escaping the object renders "+
				"the literal text \"[object Object]\" and the operator learns nothing. "+
				"Read the fields — see fleetMessages in orders.js.", rel)
		}

		// And the positive: the description is the part a person reads, so a page
		// handling these must name it.
		if !strings.Contains(src, ".desc") {
			t.Errorf("%s renders fleet messages but never reads .desc.\n\n"+
				"The description is the whole message — \"Cannot find path to [X]\" — "+
				"and a code alone sends the operator to a vendor manual.", rel)
		}
	}
}
