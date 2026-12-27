package acts

import (
	"database/sql"
	"errors"
	"slices"
	"testing"

	"shingo/protocol"

	"shingocore/asks"
	"shingocore/internal/fault"
)

// TestRun_WhatADoorAnswers: the three answers of a door and its panic, each as
// the caller of run reads it, and the outcome a door that takes the act hands
// to close. The door is a fake: it opens no transaction, so close is given none.
func TestRun_WhatADoorAnswers(t *testing.T) {
	t.Parallel()
	left := 55
	lost := errors.New("the read was lost")
	for _, c := range []struct {
		name    string
		door    Door
		status  int
		err     fault.Whose
		closing bool
	}{
		{"taken", func(a Act, close Close) asks.Result {
			if err := close(nil, Outcome{Body: a.Act, Count: &left, AsOfEra: a.Era, AsOf: a.Row}); err != nil {
				return asks.CouldNot("load the bin", err)
			}
			return asks.Result{Status: protocol.AnswerOK, Body: a.Act}
		}, protocol.AnswerOK, fault.None, true},
		{"refused", func(Act, Close) asks.Result {
			return asks.Result{Status: protocol.AnswerRefused, Sentence: "another bin stands there"}
		}, protocol.AnswerRefused, fault.None, false},
		{"could not", func(Act, Close) asks.Result { return asks.CouldNot("read the bin", lost) },
			protocol.AnswerFailed, fault.Row, false},
		{"a panic", func(Act, Close) asks.Result { panic("no bin") }, protocol.AnswerFailed, fault.Row, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			a := Act{Station: "edge.one", LogAct: protocol.LogAct{Act: "a-1", Kind: protocol.AskBinLoad}, Era: 2, Row: 7}
			var closed []Outcome
			res := c.door.run(a, func(_ *sql.Tx, o Outcome) error {
				closed = append(closed, o)
				return nil
			})
			if res.Status != c.status || fault.Of(res.Err) != c.err {
				t.Errorf("the door answers %d with a fault of %s, want %d of %s", res.Status, fault.Of(res.Err), c.status, c.err)
			}
			if c.closing != (len(closed) == 1) {
				t.Fatalf("the act was closed on %+v, want it closed once: %v", closed, c.closing)
			}
			if c.closing && (*closed[0].Count != 55 || closed[0].AsOfEra != 2 || closed[0].AsOf != 7) {
				t.Errorf("the act was closed on %+v, want the count 55 as of row 2/7", closed[0])
			}
		})
	}
}

// TestRunner_NamesNoKindUntilTheFirstFourHaveADoor: the kinds the ack names are
// none until a LOAD, a CLEAR, a PUSH and a count each have a door, and then
// every kind that has one, sorted.
func TestRunner_NamesNoKindUntilTheFirstFourHaveADoor(t *testing.T) {
	t.Parallel()
	r := NewRunner(nil, nil, nil)
	for _, k := range []string{protocol.AskQualityHold, protocol.AskBinPush, protocol.AskBinLoad, protocol.AskBinCount} {
		r.Register(map[string]Door{k: nil})
		if got := r.Kinds(); got != nil {
			t.Fatalf("with no door for a CLEAR the kinds are %q, want none", got)
		}
	}
	r.Register(map[string]Door{protocol.AskBinClear: nil})
	want := []string{protocol.AskBinClear, protocol.AskBinCount, protocol.AskBinLoad, protocol.AskBinPush, protocol.AskQualityHold}
	if got := r.Kinds(); !slices.Equal(got, want) {
		t.Errorf("the kinds are %q, want %q", got, want)
	}
}
