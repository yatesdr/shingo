package dispatch

import (
	"slices"
	"strconv"
	"strings"
	"testing"
)

// Which orders can reach an Edge's orders table, and whether a compound child
// is one of them. compound.go copies the parent's origin_id and class onto
// every child, and protocol.OrderProjection carries no parent marker, so an
// Edge row with an origin may be a dig leg, not the order the episode opened.
// There are two doors and they answer differently:
//
//   - the push (dispatch/lifecycle_service.go) is scoped by admission, which
//     compound children do not route through: no child is pushed;
//   - the reconcile (messaging/core_data_service.go) is scoped by
//     ListActiveOrdersByStation, which filters on station_id and status only;
//     a child inherits its parent's station_id, so legs are sent down and the
//     Edge creates rows for them (checkOwnership's doc says so).
//
// A parent filter on that query would take legs off the Edge board, a change
// to what an operator sees, so the census states the split as a fact.

// projectionDoor is one production site that turns a Core order row into a
// protocol.OrderProjection bound for an Edge.
type projectionDoor struct {
	site          string // module-root-relative path, the call's own file
	name          string // what the door IS
	carriesChild  bool   // can a compound child (ParentOrderID != nil) go through it
	whyThatAnswer string
}

// projectionDoors is the whole list. A site not on it fails the census.
var projectionDoors = []projectionDoor{
	{
		site:         "dispatch/lifecycle_service.go",
		name:         "the push — an order Core just admitted, projected to the station that owns it",
		carriesChild: false,
		whyThatAnswer: "its scope is admission, and a dig's issue (issueLegsTx) does not route through admission; " +
			"see projectOrder's doc comment, which ties the scope to the function on purpose",
	},
	{
		site:         "messaging/core_data_service.go",
		name:         "the reconcile — every active order for the asking station that the Edge did not name",
		carriesChild: true,
		whyThatAnswer: "ListActiveOrdersByStation filters on station_id and status only; a child inherits its " +
			"parent's station_id and the Edge never names a row it has never had",
	},
	{
		site:         "dispatch/clear_home.go",
		name:         "the home clear's push — the clear's parent and each child, to the station that asked",
		carriesChild: true,
		whyThatAnswer: "the clear's children are its moves and the station's board draws them (the partial coming " +
			"home, the empty going to its spot or, on the trade, to the partial's); nothing admits a child, so " +
			"the door pushes each row itself (projectClear). The trade re-plans the partial's move in place and " +
			"does not push it again: the projection carries neither its plan nor its sibling. A pushed child " +
			"is a plain row to the Edge: the wire carries no parent marker",
	},
}

// projectionSites returns every production line that builds a projection, as
// "path:line". The declaration of ProjectionFor itself is not a site.
func projectionSites(sources map[string]string) []string {
	var out []string
	for path, src := range sources {
		for i, line := range strings.Split(src, "\n") {
			trimmed := strings.TrimSpace(line)
			if strings.HasPrefix(trimmed, "//") {
				continue
			}
			if strings.HasPrefix(trimmed, "func ProjectionFor(") {
				continue
			}
			if strings.Contains(line, "ProjectionFor(") {
				out = append(out, path+":"+strconv.Itoa(i+1))
			}
		}
	}
	slices.Sort(out)
	return out
}

// projectOrderSites returns every production call of the push helper, as
// "path:Func", the function the call sits in (Type.Method for a method), so
// an edit that only moves lines moves no site. Its own declaration is not a
// call site.
func projectOrderSites(sources map[string]string) []string {
	var out []string
	for path, src := range sources {
		fn := ""
		for line := range strings.SplitSeq(src, "\n") {
			trimmed := strings.TrimSpace(line)
			if strings.HasPrefix(trimmed, "//") {
				continue
			}
			if strings.HasPrefix(line, "func ") {
				fn = funcNameOf(line)
			}
			if strings.HasPrefix(trimmed, "func (s *LifecycleService) projectOrder(") {
				continue
			}
			if strings.Contains(line, "projectOrder(") {
				out = append(out, path+":"+fn)
			}
		}
	}
	slices.Sort(out)
	return out
}

// funcNameOf names the function a top-level `func` line declares: "Name", or
// "Type.Name" for a method on Type or *Type.
func funcNameOf(line string) string {
	rest := strings.TrimPrefix(line, "func ")
	recv := ""
	if strings.HasPrefix(rest, "(") {
		end := strings.Index(rest, ")")
		if end < 0 {
			return ""
		}
		fields := strings.Fields(rest[1:end])
		recv = strings.TrimLeft(fields[len(fields)-1], "*") + "."
		rest = strings.TrimSpace(rest[end+1:])
	}
	if i := strings.IndexAny(rest, "[("); i >= 0 {
		rest = rest[:i]
	}
	return recv + rest
}

// fileOf strips the ":line" a site carries.
func fileOf(site string) string {
	if i := strings.LastIndex(site, ":"); i >= 0 {
		return site[:i]
	}
	return site
}

// TestCensus_OrderProjectionDoors pins that every way an order reaches an Edge's
// orders table is on the list above, with its child answer recorded.
func TestCensus_OrderProjectionDoors(t *testing.T) {
	t.Parallel()
	named := map[string]bool{}
	for _, d := range projectionDoors {
		named[d.site] = true
	}

	sites := projectionSites(scanCoreSources(t))
	if len(sites) == 0 {
		t.Fatal("no projection sites found at all; the scanner is broken, not the code")
	}

	var unnamed []string
	seen := map[string]bool{}
	for _, s := range sites {
		f := fileOf(s)
		seen[f] = true
		if !named[f] {
			unnamed = append(unnamed, s)
		}
	}
	if len(unnamed) > 0 {
		t.Errorf(`projection site(s) not on the door list: %v

A new way for a Core order to reach an Edge's orders table has opened. Add it to
projectionDoors WITH its answer to "can a compound child go through this", and
say why. The answer is what a reader of Edge rows needs and cannot recover
afterwards — the wire type carries no parent marker.`, unnamed)
	}
	for _, d := range projectionDoors {
		if !seen[d.site] {
			t.Errorf("door %q (%s) no longer builds a projection; delete it from the list or fix the scanner", d.site, d.name)
		}
	}
}

// TestCompoundChildren_AreNeverPushed is the half of the invariant that holds,
// for the push path. The guard is structural: projectOrder is called from
// exactly two places, both of them admitted orders, and compound.go is neither.
// projectOrder itself would project a child (a child carries its parent's
// station_id, so the StationID != "" guard does not stop one), which is why
// the call-site set is what is pinned.
func TestCompoundChildren_AreNeverPushed(t *testing.T) {
	t.Parallel()
	want := []string{
		"dispatch/lifecycle_service.go:LifecycleService.createInbound", // the Edge wire intake's own echo, and a tap's trip out of a loader's window
		"dispatch/loader_replenish.go:Dispatcher.projectCoreAsk",       // the loader loop and the level keeper, and a request's order sent again
	}
	got := projectOrderSites(scanCoreSources(t))
	if !slices.Equal(got, want) {
		t.Errorf(`projectOrder call sites = %v, want %v.

Every caller must be a door that admits a ROOT order. A call added anywhere that
writes child rows — dispatch/compound.go above all — would put legs on an Edge
board carrying their parent's origin_id, and nothing downstream could tell them
from the order the episode was opened for.`, got, want)
	}
	for _, s := range got {
		if fileOf(s) == "dispatch/compound.go" {
			t.Errorf("dispatch/compound.go pushes a projection at %s; compound children must not be pushed", s)
		}
	}
}

// TestCensus_ProjectionScannerCatchesAPlantedCall demonstrates the census can
// fail. A census that has only ever been run against the code it describes
// cannot show it would notice anything; this runs both scanners over a synthetic
// tree with the call each is looking for planted in a compound-shaped file.
func TestCensus_ProjectionScannerCatchesAPlantedCall(t *testing.T) {
	t.Parallel()
	synthetic := map[string]string{
		"dispatch/compound.go": "package dispatch\n" +
			"// d.lifecycle.projectOrder(child) — a comment must not count\n" +
			"func write() {\n\td.lifecycle.projectOrder(child)\n}\n",
		"messaging/other.go": "package messaging\n\tout = append(out, dispatch.ProjectionFor(o))\n",
	}

	calls := projectOrderSites(synthetic)
	if !slices.Equal(calls, []string{"dispatch/compound.go:write"}) {
		t.Errorf("projectOrder scanner found %v, want the planted call in dispatch/compound.go's write and nothing from the comment", calls)
	}
	builds := projectionSites(synthetic)
	if !slices.Equal(builds, []string{"messaging/other.go:2"}) {
		t.Errorf("projection scanner found %v, want the planted build at messaging/other.go:2", builds)
	}
}
