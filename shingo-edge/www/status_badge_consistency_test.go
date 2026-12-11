package www

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"
)

// TestEdgeStatusBadgesUseSharedClasses pins that the order partials
// (orders-body.html, production-body.html) draw an order's status with the
// shared `badge badge-{{.Status}}` markup and never the bare
// `<span class="status-badge">` (the size pill, no colour), so an order shows
// the same coloured pill on Core's and Edge's Orders pages.
//
// Scar: Edge's status badges rendered uncoloured while the templates emitted
// only .status-badge.
func TestEdgeStatusBadgesUseSharedClasses(t *testing.T) {
	t.Parallel()
	cases := []struct {
		path  string
		want  string // substring required to be present
		veto  string // substring required to be ABSENT
		label string
	}{
		{
			path:  filepath.Join("templates", "partials", "orders-body.html"),
			want:  `class="badge badge-{{.Status}}"`,
			veto:  `class="status-badge">{{.Status}}`,
			label: "orders partial status cell",
		},
		{
			path:  filepath.Join("templates", "partials", "production-body.html"),
			want:  `class="badge badge-{{.Status}}"`,
			veto:  `class="status-badge">{{.Status}}`,
			label: "production partial per-order status",
		},
	}

	for _, tc := range cases {
		t.Run(tc.label, func(t *testing.T) {
			body, err := os.ReadFile(tc.path)
			if err != nil {
				t.Fatalf("read %s: %v", tc.path, err)
			}
			src := string(body)
			if !containsCaseSensitive(src, tc.want) {
				t.Errorf("%s: expected substring %q not found — status cell is not using badge-{{.Status}} pattern", tc.path, tc.want)
			}
			if containsCaseSensitive(src, tc.veto) {
				t.Errorf("%s: forbidden legacy substring %q still present — should have been migrated", tc.path, tc.veto)
			}
		})
	}
}

func containsCaseSensitive(haystack, needle string) bool {
	return regexp.MustCompile(regexp.QuoteMeta(needle)).FindStringIndex(haystack) != nil
}
