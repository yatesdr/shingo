package www

import (
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"shingo/protocol/testutil"
)

// TestStation_NoHoverOnlyWords: the station is a touch panel with no hover,
// so its scripts write no title attribute, title property or SVG <title>: a
// reason goes where a tap shows it (the tile's panel, a confirm) or it goes.
// Counted per file, comments dropped (readJS). The one file allowed is the
// flow picture: renderFlowPicture is shared with Processes
// (processes-desktop.js imports it), where a mouse reads its four <title>s.
// EXPIRY: when the station's flow panel stops drawing renderFlowPicture's
// SVG, or the picture stops writing <title>.
func TestStation_NoHoverOnlyWords(t *testing.T) {
	t.Parallel()
	sink := regexp.MustCompile(`title="|\.title\s*=[^=]|<title>`)
	entries, err := os.ReadDir(filepath.Join("static", "operator-station"))
	testutil.MustNoErr(t, err, "read the station's scripts")
	got := map[string]int{}
	for _, e := range entries {
		if e.IsDir() || filepath.Ext(e.Name()) != ".js" {
			continue
		}
		for i, line := range strings.Split(readJS(t, e.Name()), "\n") {
			if sink.MatchString(line) {
				got[e.Name()]++
				t.Logf("%s:%d %s", e.Name(), i+1, strings.TrimSpace(line))
			}
		}
	}
	want := map[string]int{
		"operator-flow.js": 4,
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("hover-only words on the station, per file: %v, want %v (the lines are logged above)", got, want)
	}
}
