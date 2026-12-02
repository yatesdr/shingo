package protocol_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
)

// TestWireProtocolDocNoExpiryProseCountsTheSet holds the sentence of
// docs/wire-protocol.md that counts the NoExpiry subjects in words ("N
// subjects carry NO expiry at all") to the number of subjects whose DataTTLFor
// is NoExpiry. The tables around it are generated (shared/scripts/docgen,
// wire.go) and held by docgen's TestGeneratedBlocksAreCurrent, which cannot
// see the prose. The line is found by its "carry NO expiry at all" phrase, and
// only the count word in it is checked.
func TestWireProtocolDocNoExpiryProseCountsTheSet(t *testing.T) {
	n := 0
	for _, s := range protocol.AllSubjects() {
		if protocol.DataTTLFor(s) == protocol.NoExpiry {
			n++
		}
	}
	for _, line := range strings.Split(readDoc(t), "\n") {
		if !strings.Contains(line, "carry NO expiry at all") {
			continue
		}
		if !strings.Contains(line, countWord(n)) {
			t.Errorf("prose says %q but %d subjects are NoExpiry in protocol/expiry.go — update the prose (the table above it is generated)",
				strings.TrimSpace(line), n)
		}
		return
	}
	t.Fatalf("the \"carry NO expiry at all\" prose sentence is gone from docs/wire-protocol.md — restore it or repoint this pin")
}

func countWord(n int) string {
	words := map[int]string{2: "Two", 3: "Three", 4: "Four", 5: "Five", 6: "Six", 7: "Seven", 8: "Eight", 9: "Nine",
		10: "Ten", 11: "Eleven", 12: "Twelve"}
	if w, ok := words[n]; ok {
		return w
	}
	// Outside the words the prose should spell the set out instead of counting;
	// the digit string still lets the test fail loudly rather than silently pass.
	return fmt.Sprintf("%d", n)
}

func readDoc(t *testing.T) string {
	t.Helper()
	root, err := repoRoot()
	testutil.MustNoErr(t, err, "repo root")
	b, err := os.ReadFile(filepath.Join(root, "docs", "wire-protocol.md"))
	testutil.MustNoErr(t, err, "read docs/wire-protocol.md")
	return string(b)
}
