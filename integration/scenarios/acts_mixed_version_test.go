//go:build docker

package scenarios

// A press between this build and a peer at v0.24.2, which knows a press as an
// ask alone. Both sides are this build's, and every message between them
// carries only what v0.24.2 reads and writes (olderWire), as in
// station_log_ship_test.go's withoutAckLog.

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"shingo/protocol"

	edgeengine "shingoedge/engine"
	"shingoedge/store/stationlog"
)

// olderKeys are the keys v0.24.2 has in the bodies a press and the station's
// log travel in; a body not named here goes through whole.
var olderKeys = map[string]string{
	protocol.SubjectEdgeHeartbeatAck: "server_ts timezone display_name feeds owned asks ephemeral_topic log",
	protocol.SubjectEdgeAnswer:       "kind status sentence body rows",
	protocol.SubjectEdgeAsk:          "kind body",
	protocol.SubjectLogPage:          "era first rows",
	protocol.AskBinLoad:              "node_name bin_id epoch expect payload_code uop_count manifest",
	protocol.AskBinClear:             "node_name bin_id bin_type_code unload layers",
	protocol.AskBinPush:              "bin_id",
	protocol.AskBinCount:             "node_name bin_id epoch actual_uop actor log_era log_id gen",
	"the log on a heartbeat":         "era head starts",
}

// olderRows are the kinds of row v0.24.2's station writes in its log.
const olderRows = "start reading draw told seat_created seat_deleted bind leave release capture pile_drain count " +
	"hold_carried hold_cleared hold_dropped stop stop_lifted correction core_not_heard core_heard cutover write_off"

// olderWire is what crossed between a side of this build and one at v0.24.2.
type olderWire struct {
	t       *testing.T
	presses []string // the kinds asked of a bin, in order
	forever []string // those with no expiry
	rows    []string // the kinds of the log's rows v0.24.2 does not know
	answers map[string]protocol.EdgeAnswer
}

// withAnOlderPeer has every later message of the cell carry what v0.24.2 knows,
// and the station hear Core so.
func (c *ksrCell) withAnOlderPeer() *olderWire {
	c.t.Helper()
	w := &olderWire{t: c.t, answers: map[string]protocol.EdgeAnswer{}}
	c.bus.RewriteCoreToEdge(w.carry)
	c.bus.RewriteEdgeToCore(w.carry)
	mustNil(c.t, c.edge.Heartbeat(), "the heartbeat, which the older peer answers")
	c.settle()
	return w
}

func (w *olderWire) carry(raw []byte) []byte {
	var env protocol.Envelope
	var d protocol.Data
	if json.Unmarshal(raw, &env) != nil || env.Type != protocol.TypeData || env.DecodePayload(&d) != nil {
		return raw
	}
	body := map[string]json.RawMessage{}
	if json.Unmarshal(d.Body, &body) != nil {
		return raw
	}
	keep(body, d.Subject)
	switch d.Subject {
	case protocol.SubjectEdgeHeartbeat:
		if log := map[string]json.RawMessage{}; json.Unmarshal(body["log"], &log) == nil {
			keep(log, "the log on a heartbeat")
			body["log"] = w.encode(log)
		}
	case protocol.SubjectEdgeAsk:
		var kind string
		press := map[string]json.RawMessage{}
		mustNil(w.t, json.Unmarshal(body["kind"], &kind), "the ask's kind")
		mustNil(w.t, json.Unmarshal(body["body"], &press), "the ask's body")
		keep(press, kind)
		body["body"] = w.encode(press)
		if strings.HasPrefix(kind, "bin.") {
			w.presses = append(w.presses, kind)
		}
		if env.ExpiresAt.IsZero() {
			w.forever = append(w.forever, kind)
		}
	case protocol.SubjectEdgeAnswer:
		var a protocol.EdgeAnswer
		mustNil(w.t, json.Unmarshal(d.Body, &a), "Core's answer")
		w.answers[env.CorID] = a
	case protocol.SubjectLogPage:
		var rows []protocol.LogRow
		mustNil(w.t, json.Unmarshal(body["rows"], &rows), "the page's rows")
		for _, r := range rows {
			if !slices.Contains(strings.Fields(olderRows), r.Kind) {
				w.rows = append(w.rows, r.Kind)
			}
		}
	}
	d.Body = w.encode(body)
	env.Payload = w.encode(&d)
	return w.encode(&env)
}

func (w *olderWire) encode(v any) json.RawMessage {
	raw, err := json.Marshal(v)
	mustNil(w.t, err, "encode for the older peer")
	return raw
}

// keep takes the keys out of body that v0.24.2 does not have in what.
func keep(body map[string]json.RawMessage, what string) {
	keys, named := olderKeys[what]
	for k := range body {
		if named && !slices.Contains(strings.Fields(keys), k) {
			delete(body, k)
		}
	}
}

// TestScenario_Acts_AnOlderCoreIsAskedAsBefore: a station of this build whose
// Core is at v0.24.2. A CLEAR, a LOAD and a count each go as an ask that
// expires, for that Core does a late one whatever stands there by then, and
// none is a row of the log, which it could not read. The counts agree after
// each, with the strokes between them.
// cost: about 9 s: its own Core, Edge and databases: the press is one side's and what an older one takes the other's.
func TestScenario_Acts_AnOlderCoreIsAskedAsBefore(t *testing.T) {
	t.Parallel()
	c := newActsCell(t)
	w := c.withAnOlderPeer()
	c.partial()
	// That Core makes no trip for a bin, and the person is told so: the press
	// stands all the same.
	press := func(what string, door func() error) {
		var none *edgeengine.TripError
		if err := c.answered(door); err != nil && (!errors.As(err, &none) || !none.Warn) {
			t.Errorf("%s returned %v, want it done", what, err)
		}
	}
	press("the CLEAR", c.clear)
	c.wantCount("after the CLEAR", 0, "the bin was emptied")
	press("the LOAD of 60", func() error { return c.load(60) })
	c.strokes(5)
	c.settle()
	c.wantCount("after the LOAD", 55, "60 less the 5 drawn since")
	press("the count of 33", func() error { return c.count(33) })
	c.strokes(1)
	c.settle()
	c.wantCount("after the count", 32, "33 less the one drawn since")
	if got, want := fmt.Sprint(w.presses), "[bin.clear bin.load bin.count]"; got != want {
		t.Errorf("the station asked %s, want %s", got, want)
	}
	if len(w.forever) > 0 || len(w.rows) > 0 {
		t.Errorf("sent with no expiry: %v; rows in the log an older Core cannot read: %v; want neither", w.forever, w.rows)
	}
}

// TestScenario_Acts_AnOlderStationIsAnsweredAsBefore: a station at v0.24.2 sends
// its presses as asks in v0.24.2's own words, and heads and pages of its log
// that say nothing of a press. Core does each when it is asked and answers it,
// with the bin's load and count that station seats from the answer.
// cost: about 9 s: its own Core, Edge and databases: the press is one side's and its answer the other's.
func TestScenario_Acts_AnOlderStationIsAnsweredAsBefore(t *testing.T) {
	t.Parallel()
	c := newActsCell(t)
	w := c.withAnOlderPeer()
	c.partial()
	db := c.core.eng.DB()
	bin := func() (held int, load int64) {
		mustNil(t, db.QueryRow(`SELECT uop_remaining, delta_epoch FROM bins WHERE id = $1`, c.bin).Scan(&held, &load), "the bin")
		return held, load
	}
	// ask sends one of v0.24.2's requests, and returns Core's answer with what
	// that station reads from its body.
	type read struct {
		BinID int64 `json:"bin_id"`
		Load  int64 `json:"delta_epoch"`
		Left  int   `json:"uop_remaining"`
	}
	ask := func(kind, body string) (protocol.EdgeAnswer, read) {
		t.Helper()
		env, err := protocol.NewDataEnvelope(protocol.SubjectEdgeAsk,
			protocol.Address{Role: protocol.RoleEdge, Station: "edge.test"}, protocol.Address{Role: protocol.RoleCore},
			&protocol.EdgeAsk{Kind: kind, Body: json.RawMessage(body)})
		mustNil(t, err, kind)
		mustNil(t, c.edge.Engine.SendEnvelope(env), kind)
		c.settle()
		a, answered := w.answers[env.ID]
		if !answered {
			t.Fatalf("Core has not answered the %s of an older station", kind)
		}
		var got read
		if a.Status == protocol.AnswerOK {
			mustNil(t, json.Unmarshal(a.Body, &got), kind)
		}
		return a, got
	}
	want := func(kind string, a protocol.EdgeAnswer, got read, left int) {
		t.Helper()
		held, load := bin()
		if a.Kind != kind || a.Status != protocol.AnswerOK || got != (read{c.bin, load, left}) || held != left {
			t.Errorf("the %s: Core answers %d %q with %+v and holds the bin at %d, want it done and the bin %d of load %d at %d",
				kind, a.Status, a.Sentence, got, held, c.bin, load, left)
		}
	}

	a, got := ask(protocol.AskBinClear, fmt.Sprintf(`{"node_name":%q,"bin_id":%d}`, ksrLine, c.bin))
	want(protocol.AskBinClear, a, got, 0)
	_, load := bin()
	a, got = ask(protocol.AskBinLoad, fmt.Sprintf(`{"node_name":%q,"bin_id":%d,"epoch":%d,"payload_code":%q,`+
		`"uop_count":60,"manifest":null}`, ksrLine, c.bin, load, ksrPartA))
	want(protocol.AskBinLoad, a, got, 60)
	c.strokes(5)
	c.settle()
	head, err := stationlog.Head(c.edge.DB.DB)
	mustNil(t, err, "the station log's head")
	_, load = bin()
	a, got = ask(protocol.AskBinCount, fmt.Sprintf(`{"node_name":%q,"bin_id":%d,"epoch":%d,"actual_uop":33,"actor":"line-counter",`+
		`"log_era":%d,"log_id":%d,"gen":%d}`, ksrLine, c.bin, load, head.Era, head.ID, load))
	want(protocol.AskBinCount, a, got, 33)
	a, _ = ask(protocol.AskBinLoad, fmt.Sprintf(`{"node_name":%q,"bin_id":%d,"epoch":%d,"payload_code":%q,`+
		`"uop_count":60,"manifest":null}`, ksrLine, c.bin, load-1, ksrPartA))
	if held, _ := bin(); a.Status != protocol.AnswerRefused || a.Sentence == "" || held != 33 {
		t.Errorf("a LOAD made on what the bin held before: Core answers %d %q and holds it at %d, want it refused in words "+
			"and the bin at 33", a.Status, a.Sentence, held)
	}
}
