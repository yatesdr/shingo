package plc

import (
	"sync/atomic"
	"testing"

	"shingoedge/config"
	"shingoedge/store/counters"
)

// panicEmitter wraps mockEmitter to panic on EmitCounterReadError, the
// path pollCounter takes when ReadTag fails. Used to verify pollCounterSafe
// recovers a panic in one counter's poll body.
type panicEmitter struct {
	mockEmitter
	tripped atomic.Bool
}

func (p *panicEmitter) EmitCounterReadError(rpID int64, plcName, tagName, errMsg string) {
	p.tripped.Store(true)
	panic("simulated downstream emit panic")
}

// TestPollCounterSafe_RecoversFromPanic: a panic in one counter's poll body
// does not kill the polling goroutine (pollCounterSafe recovers it), so one bad
// counter cannot stop counting for the whole edge.
func TestPollCounterSafe_RecoversFromPanic(t *testing.T) {
	t.Parallel()
	cfg := config.Defaults()
	emitter := &panicEmitter{}
	mgr := newTestManager(nil, cfg, emitter, nil)

	// Seed a connected PLC so IsConnected returns true and we reach the
	// ReadTag → emit path. ReadTag returns an error because no tag is
	// registered, which triggers EmitCounterReadError → panic.
	mgr.plcs["logix_test"] = &ManagedPLC{
		Name:   "logix_test",
		Status: "Connected",
		Values: map[string]TagValue{},
	}

	made := counters.LineCounter{
		ID:      1,
		Point:   1,
		PLCName: "logix_test",
		TagName: "Missing_Tag",
	}

	// Without the recover this call would propagate the panic out of the
	// polling goroutine and silently kill the loop.
	mgr.pollCounterSafe(made)

	if !emitter.tripped.Load() {
		t.Fatal("expected panicEmitter to trip; pollCounter did not reach EmitCounterReadError")
	}
}
