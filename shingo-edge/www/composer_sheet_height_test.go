package www

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"shingo/protocol/testutil"
)

// TestComposerSheetNeverExceedsTheViewport pins .os-comp-sheet's height: its
// block carries `height: min(700px, calc(100vh - 24px))` and no bare height
// that would override it. The sheet sits at the bottom of the station
// viewport, so on a short screen (1366x768, a window not maximised) a bare
// 700 px puts its top and close button above the frame; min() keeps 700 px
// where there is room in one declaration. With no layout engine here, the
// pin is over the declaration; what the sheet measures is the shots harness's.
func TestComposerSheetNeverExceedsTheViewport(t *testing.T) {
	t.Parallel()

	css, err := os.ReadFile(filepath.Join("static", "operator-station", "composer.css"))
	testutil.MustNoErr(t, err, "read composer.css")

	// The .os-comp-sheet rule: the selector's block, up to the next `}`.
	re := regexp.MustCompile(`(?s)\.os-comp-sheet\s*\{([^}]*)\}`)
	m := re.FindSubmatch(css)
	if m == nil {
		t.Fatal("composer.css has no .os-comp-sheet rule — the selector moved, and this pin with it")
	}
	block := string(m[1])

	const want = "height: min(700px, calc(100vh - 24px))"
	if !strings.Contains(block, want) {
		t.Errorf(".os-comp-sheet's height is not %q.\n  The sheet is bottom-anchored at a fixed 700px, so on a screen shorter "+
			"than that its top — with the close affordance — is above the viewport edge. "+
			"Block as read:\n%s", want, block)
	}
	// A bare height later in the same block would override the min() — guard
	// the pin against the "fix" that adds a second height and keeps the first.
	// Comments are stripped first: they explain the rule and may name it.
	withoutComments := regexp.MustCompile(`(?s)/\*.*?\*/`).ReplaceAllString(block, "")
	if got := len(regexp.MustCompile(`height\s*:`).FindAllString(withoutComments, -1)); got != 1 {
		t.Errorf(".os-comp-sheet declares height %d times; the min() must be the only one.\n%s", got, block)
	}
}
