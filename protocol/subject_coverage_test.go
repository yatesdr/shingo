package protocol_test

import (
	"os"
	"regexp"
	"strings"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
)

// TestEveryInboundSubjectIsRegisteredAtItsCompositionRoot pins that every
// subject in EdgeInboundSubjects() is registered in the Edge's main.go: a
// listed subject with no handler is a boot failure (the composition root
// log.Fatalfs on it), not a test failure. Core builds its router in a file a
// test calls; the Edge builds its router inline in main(), so this reads
// main.go as data, the cheap version of Core's check.
//
// Scar: a loader change deleted the Edge's below-threshold handler and its
// registration and left the subject in EdgeInboundSubjects(). Every suite
// stayed green, since nothing outside main() reads the list; the Edge would
// have refused to boot on the first deploy.
func TestEveryInboundSubjectIsRegisteredAtItsCompositionRoot(t *testing.T) {
	t.Parallel()
	cases := []struct {
		side     string
		root     string
		subjects []string
		// optional names a subject whose registration is legitimately
		// conditional. The boot check gates on the same condition.
		optional map[string]string
	}{
		{
			side:     "Edge",
			root:     "../shingo-edge/cmd/shingoedge/main.go",
			subjects: protocol.EdgeInboundSubjects(),
		},
	}

	for _, c := range cases {
		src, err := os.ReadFile(c.root)
		if err != nil {
			t.Fatalf("%s: read %s: %v (if the composition root moved, repoint this test "+
				"rather than deleting it — it is the only thing between a deleted handler "+
				"and a box that will not start)", c.side, c.root, err)
		}
		text := string(src)

		for _, subject := range c.subjects {
			name := constNameFor(t, subject)
			if _, ok := c.optional[name]; ok {
				continue
			}
			// A registration names the constant, not the wire string.
			registered := regexp.MustCompile(`RegisterSubject\([^)]*\bprotocol\.` + regexp.QuoteMeta(name) + `\b`).
				MatchString(text)
			if !registered {
				t.Errorf("%s lists %s (%q) as inbound but %s registers no handler for it.\n\n"+
					"This is not a style problem. The composition root walks its own inbound "+
					"list at boot and log.Fatalf's on the first subject it cannot serve, so "+
					"the process will not start.\n\n"+
					"If the subject is retired, remove it from the list in the SAME change "+
					"that removes the handler. If it is new, register it.",
					c.side, name, subject, c.root)
			}
		}
	}
}

// constNameFor maps a wire value back to its Subject* constant name by reading
// types.go, so the test reports the identifier a person would grep for rather
// than the string.
func constNameFor(t *testing.T, wire string) string {
	t.Helper()
	src, err := os.ReadFile("types.go")
	testutil.MustNoErr(t, err, "read types.go")
	re := regexp.MustCompile(`(?m)^\s*(?:const\s+)?(Subject\w+)\s*=\s*"` + regexp.QuoteMeta(wire) + `"`)
	if m := re.FindStringSubmatch(string(src)); m != nil {
		return m[1]
	}
	// A few subjects are declared in their own files; fall back to a scan.
	entries, err := os.ReadDir(".")
	testutil.MustNoErr(t, err, "read protocol dir")
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") {
			continue
		}
		b, err := os.ReadFile(e.Name())
		if err != nil {
			continue
		}
		if m := re.FindStringSubmatch(string(b)); m != nil {
			return m[1]
		}
	}
	t.Fatalf("no Subject* constant declares the wire value %q — the inbound list and the "+
		"constants have diverged", wire)
	return ""
}
