package www

import (
	"fmt"
	"io/fs"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"shingo/protocol/testutil"
)

// TestTemplatesHaveNoDuplicateAttributes pins that no template tag carries
// the same attribute twice. `<div class="card" class="mb-4">` renders: every
// HTML parser keeps the first and drops the rest in silence, html/template
// does not warn, and no linter here looks, so the second value never applies.
// It checks duplicates on one tag only, not which attributes exist.
//
// Scar: 23 tags carried one, 22 in processes.html, so the claim editor's
// form-group--nogap, mb-4 and mt-3 had never once taken effect.
func TestTemplatesHaveNoDuplicateAttributes(t *testing.T) {
	t.Parallel()
	// '<name', then anything that is not an angle bracket outside quotes, then
	// '>'. Quoted runs are consumed whole so an attribute value containing '>'
	// cannot end the tag early.
	tagRe := regexp.MustCompile(`(?s)<([a-zA-Z][-a-zA-Z0-9]*)((?:[^<>"']|"[^"]*"|'[^']*')*?)>`)
	attrRe := regexp.MustCompile(`(?s)(?:^|\s)([-a-zA-Z_:][-a-zA-Z0-9_:.]*)\s*=`)

	var offenders []string
	err := fs.WalkDir(templatesFS, "templates", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || filepath.Ext(p) != ".html" {
			return err
		}
		body, err := fs.ReadFile(templatesFS, p)
		if err != nil {
			return err
		}
		src := string(body)
		for _, tag := range tagRe.FindAllStringSubmatchIndex(src, -1) {
			name := src[tag[2]:tag[3]]
			attrs := src[tag[4]:tag[5]]
			seen := map[string]bool{}
			for _, m := range attrRe.FindAllStringSubmatch(attrs, -1) {
				a := strings.ToLower(m[1])
				if seen[a] {
					line := strings.Count(src[:tag[0]], "\n") + 1
					offenders = append(offenders, fmt.Sprintf("%s:%d <%s> repeats %q", p, line, name, a))
				}
				seen[a] = true
			}
		}
		return nil
	})
	testutil.MustNoErr(t, err, "walk templates")
	if len(offenders) > 0 {
		sort.Strings(offenders)
		t.Errorf("%d tag(s) carry a duplicate attribute. The parser keeps the FIRST and drops the rest, "+
			"so the later value never applies and nothing else reports it. Merge them into one "+
			"attribute — class=\"a b\", style=\"x; y\":\n  %s",
			len(offenders), strings.Join(offenders, "\n  "))
	}
}
