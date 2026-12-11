package www

import (
	"io/fs"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"shingo/protocol/testutil"
)

// TestNoInlineEventHandlersInTemplates pins the style guide's "no inline
// event handlers" rule (docs/ui-style-guide/28-event-handling-delegated-actions.md):
// templates bind events through data-action / data-action-<event> attributes
// the page script wires to delegated listeners (shared/dom.js
// delegateActions). An inline on<event>="foo()" needs foo as a window global,
// which blocks module scripts and CSP-friendly loading. It walks every
// template, partials included, for the events the regex names (add a new one
// there); the allowlist, empty, is where a justified exception would go.
func TestNoInlineEventHandlersInTemplates(t *testing.T) {
	t.Parallel()
	eventRe := regexp.MustCompile(`(?i)\bon(click|change|input|blur|keydown|submit|focus|keyup|mousedown|mouseup)\s*=`)
	allowlist := []string{
		// (empty — see comment above)
	}

	root := "templates"
	err := fs.WalkDir(templatesFS, root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		if filepath.Ext(p) != ".html" {
			return nil
		}
		for _, allowed := range allowlist {
			if strings.HasSuffix(p, allowed) {
				return nil
			}
		}
		body, err := fs.ReadFile(templatesFS, p)
		if err != nil {
			t.Errorf("read %s: %v", p, err)
			return nil
		}
		lines := strings.Split(string(body), "\n")
		for i, line := range lines {
			if eventRe.MatchString(line) {
				t.Errorf("%s:%d inline event handler — use data-action[-event] + delegateActions instead\n  %s",
					p, i+1, strings.TrimSpace(line))
			}
		}
		return nil
	})
	testutil.MustNoErr(t, err, "walk templates")
}
