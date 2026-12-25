package main

import (
	"os"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/asks"
	"shingocore/www"
)

// TestCensus_AskKinds fences the kinds Core answers on the ask pair
// (protocol/ask.go), as TestCensus_Issuers fences order issuers, so the pair
// does not regrow a surface one undocumented kind at a time. The server is
// built as main builds it (buildAskServer over www.Doors.AskDoors) and answers
// exactly protocol.AskKinds, each over the www.Doors body named beside it; the
// LOAD, the CLEAR, the PUSH, the home clear, the loader retrieve, the part create
// and the changeover act replay a repeat. Each retired machine route
// is absent from www/router.go, so no unauthenticated machine write returns.
// A nil *www.Doors is enough: registration takes method values.
func TestCensus_AskKinds(t *testing.T) {
	t.Parallel()
	var d *www.Doors
	census := []struct {
		kind    string
		retired string // the HTTP route that answered through the same body, gone
		door    asks.Door
		replay  bool
	}{
		// Writes the bin and orders its trip, as the CLEAR below, and the PUSH
		// orders a trip: a repeat gets its first answer, which names that order.
		{protocol.AskBinLoad, `r.Post("/telemetry/bin-load"`, d.AskBinLoad, true},
		{protocol.AskBinPush, "", d.AskBinPush, true},
		{protocol.AskBinCount, `r.Post("/telemetry/bin-count"`, d.AskBinCount, false},
		{protocol.AskBinClear, `r.Post("/telemetry/bin-clear"`, d.AskBinClear, true},
		{protocol.AskQualityHold, `r.Post("/telemetry/bin-quality-hold"`, d.AskQualityHold, false},
		// Authors orders and refuses a second clear of a live one: a repeat
		// gets its first answer.
		{protocol.AskClearHome, `r.Post("/telemetry/clear-home"`, d.AskClearHome, true},
		{protocol.AskPreflight, `r.Post("/inventory/preflight"`, d.AskPreflight, false},
		{protocol.AskReleasePoints, `r.Post("/release/points"`, d.AskReleasePoints, false},
		{protocol.AskHeldPartials, `r.Get("/telemetry/held-partials"`, d.AskHeldPartials, false},
		// Never had an HTTP door: answered by the landing verb.
		{protocol.AskReseat, "", d.AskReseat, false},
		// Born on the ask: the seat repair, answered by the landing verb.
		{protocol.AskSeatRepair, "", d.AskSeatRepair, false},
		// Born on the ask. Authors orders, and an unattributed ask has no
		// episode to subtract them from: a repeat gets its first answer.
		{protocol.AskLoaderRetrieve, "", d.AskLoaderRetrieve, true},
		// Born on the ask. Writes a part: a repeat, an expired one included,
		// gets its first answer.
		{protocol.AskPartCreate, "", d.AskPartCreate, true},
		// Born on the ask: a changeover START's look, which writes nothing.
		{protocol.AskChangeoverLook, "", d.AskChangeoverLook, false},
		// Born on the ask. Cancels and redirects orders: a repeat gets its
		// first answer.
		{protocol.AskChangeoverAct, "", d.AskChangeoverAct, true},
		// Born on the ask. Authors orders, and a repeat finds the first one's on
		// Core's rows (TestSpareKeep_WhatTheSpotNeeds, engine).
		{protocol.AskSpareKeep, "", d.AskSpareKeep, false},
	}

	s, err := buildAskServer(nil, nil, d)
	testutil.MustNoErr(t, err, "buildAskServer")
	want := append([]string(nil), protocol.AskKinds()...)
	sort.Strings(want)
	if got := s.Kinds(); !slices.Equal(got, want) {
		t.Errorf("the server answers %v, protocol.AskKinds is %v", got, want)
	}

	registered := d.AskDoors()
	if len(registered) != len(census) || len(census) != len(protocol.AskKinds()) {
		t.Fatalf("AskDoors has %d kinds, the census %d, protocol.AskKinds %d",
			len(registered), len(census), len(protocol.AskKinds()))
	}
	router, err := os.ReadFile("../../www/router.go")
	testutil.MustNoErr(t, err, "read www/router.go")
	for i, c := range census {
		if c.kind != protocol.AskKinds()[i] {
			t.Errorf("census row %d is %q, protocol.AskKinds has %q there", i, c.kind, protocol.AskKinds()[i])
		}
		r := registered[i]
		if r.Kind != c.kind || r.Replay != c.replay {
			t.Errorf("AskDoors row %d = {%s replay:%v}, census {%s replay:%v}", i, r.Kind, r.Replay, c.kind, c.replay)
		}
		if reflect.ValueOf(r.Door).Pointer() != reflect.ValueOf(c.door).Pointer() {
			t.Errorf("%s is registered over another body than the census names", c.kind)
		}
		if c.retired != "" && strings.Contains(string(router), c.retired) {
			t.Errorf("%s: www/router.go routes %s again — the machine doors are asks only", c.kind, c.retired)
		}
	}
}
