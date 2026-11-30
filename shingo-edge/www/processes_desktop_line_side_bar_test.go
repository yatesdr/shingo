package www

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"

	"shingo/protocol/testutil"
)

// processes_desktop_line_side_bar_test.go — the line-side bar over a module's
// cards is drawn in the page's ink, so it shows in both of the desktop's
// themes.
//
// --station is the same near-white in both themes (shared/tokens.css), since
// the station is dark by construction; the desktop draws the same picture in
// the engineer's theme, where a near-white bar vanishes on a white card. So
// the rule reads --os-station first: the desktop maps it to --text-strong
// (themed), the station to --station itself.
func TestLineSideBarIsThemedOnTheDesktop(t *testing.T) {
	t.Parallel()
	b, err := os.ReadFile(filepath.Join("static", "operator-station", "flow-picture.css"))
	testutil.MustNoErr(t, err, "read flow-picture.css")
	press := cssRule(t, string(b), ".os-flow-picture .press")
	if !hasDecl(press, "stroke", `var\(--os-station,\s*var\(--station\)\)`) {
		t.Errorf(".os-flow-picture .press: want stroke: var(--os-station, var(--station)); got %q", press)
	}

	if !regexp.MustCompile(`(?m)^\s*--os-station:\s*var\(--text-strong\);`).MatchString(cssRule(t, desktopCSS(t), ":root")) {
		t.Errorf("processes-desktop.css :root must map --os-station to --text-strong, the themed ink")
	}

	op, err := os.ReadFile(filepath.Join("static", "operator-station", "operator.css"))
	testutil.MustNoErr(t, err, "read operator.css")
	if !regexp.MustCompile(`(?m)^\s*--os-station:\s*var\(--station\);`).MatchString(string(op)) {
		t.Errorf("operator.css must map --os-station to --station, so the station's bar keeps its colour")
	}
}
