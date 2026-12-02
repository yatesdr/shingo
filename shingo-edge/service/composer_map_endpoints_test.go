package service

import (
	"encoding/json"
	"strings"
	"testing"

	"shingo/protocol/testutil"
)

// The tests in this file hold that a map edge names its endpoints and the map
// places each point once: an edge carrying its endpoints' coordinates would
// repeat a point's coordinates once per lane through it. The first rule (every
// endpoint is placed) is what makes the second safe.

// TestComposerMap_EveryEndpointIsPlaced — the lookup the page now does cannot
// miss.
//
// Core sends points and edges as two lists and NewSceneGeometry validates them
// apart, so an edge may name a point the point list does not carry. Before
// this the page drew such a lane from the edge's own copy of the coordinates
// and drew no point at either end — a lane arriving from nowhere. composerMap
// places the endpoint from the edge instead.
func TestComposerMap_EveryEndpointIsPlaced(t *testing.T) {
	t.Parallel()
	fx := seedBudgetFixture(t)
	data, err := fx.svc.ComposerForProcess(fx.processID)
	testutil.MustNoErr(t, err, "composer for process")
	if data.Map == nil || len(data.Map.Edges) == 0 {
		t.Fatal("the fixture's desktop read carries no map — this test would pass vacuously")
	}
	for _, e := range data.Map.Edges {
		if _, ok := data.Map.Points[e.From]; !ok {
			t.Errorf("edge %s->%s: %s is not in points, so the page cannot place it", e.From, e.To, e.From)
		}
		if _, ok := data.Map.Points[e.To]; !ok {
			t.Errorf("edge %s->%s: %s is not in points, so the page cannot place it", e.From, e.To, e.To)
		}
	}
}

// TestComposerMap_AnEdgeCarriesNoCoordinates is the byte rule, stated as the
// shape rather than as a number: an edge is two names and an optional set of
// four handles: no coordinate key (the endpoints are the points'), and no
// `len`, the straight-line length nothing reads.
func TestComposerMap_AnEdgeCarriesNoCoordinates(t *testing.T) {
	t.Parallel()
	fx := seedBudgetFixture(t)
	data, err := fx.svc.ComposerForProcess(fx.processID)
	testutil.MustNoErr(t, err, "composer for process")
	if data.Map == nil || len(data.Map.Edges) == 0 {
		t.Fatal("the fixture's desktop read carries no map — this test would pass vacuously")
	}
	raw, err := json.Marshal(data.Map.Edges[0])
	testutil.MustNoErr(t, err, "marshal edge")
	var keys map[string]json.RawMessage
	testutil.MustNoErr(t, json.Unmarshal(raw, &keys), "unmarshal edge")
	for k := range keys {
		switch k {
		case "from", "to", "h":
		default:
			t.Errorf("a map edge carries %q (%s); an edge is from, to and h. An endpoint is a name; the place "+
				"is Points[name], and a second copy of it ships once per incident edge.", k, strings.TrimSpace(string(raw)))
		}
	}
}
