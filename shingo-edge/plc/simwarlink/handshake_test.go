//go:build sim

package simwarlink

import (
	"context"
	"testing"
	"time"

	"shingo/protocol/clock"
	"shingoedge/config"
	"shingoedge/plc"
)

// nopEmitter satisfies plc.EventEmitter with no-ops — the handshake test only
// cares that the poll loop reaches "Connected", not about emitted events.
type nopEmitter struct{}

func (nopEmitter) EmitCounterRead(int64, string, string, int64) {}
func (nopEmitter) CountRead(plc.CountedRead) bool               { return false }
func (nopEmitter) CountLineRead(plc.CountedLineRead) bool       { return false }
func (nopEmitter) AttributeTick(_, styleID int64) plc.TickIdentity {
	return plc.TickIdentity{StyleID: styleID, Kind: plc.TickToday}
}
func (nopEmitter) EmitPLCConnected(string)                            {}
func (nopEmitter) EmitPLCDisconnected(string, error)                  {}
func (nopEmitter) EmitPLCHealthAlert(string, string)                  {}
func (nopEmitter) EmitPLCHealthRecover(string)                        {}
func (nopEmitter) EmitCounterReadError(int64, string, string, string) {}
func (nopEmitter) EmitCounterSeeded(string, string)                   {}
func (nopEmitter) EmitWarLinkConnected()                              {}
func (nopEmitter) EmitWarLinkDisconnected(error)                      {}
func (nopEmitter) EmitCurtainChanged()                                {}

// TestFakeHandshakeWithRealManager: the fake satisfies the discovery handshake
// against the real plc.Manager (poll loop → ListPLCs/ListTags → cache →
// IsConnected), so the WarlinkPLC/WarlinkTag shapes match what the manager
// consumes. The WarLink poll runs on the process clock (clock.Default, real
// time here), so the test uses a short poll rate and waits for the first tick.
func TestFakeHandshakeWithRealManager(t *testing.T) {
	cfg := &config.Config{}
	cfg.WarLink.Mode = "poll"
	cfg.WarLink.PollRate = 20 * time.Millisecond
	cfg.Sim = config.SimConfig{
		Enabled: true,
		Processes: []config.SimProcessConfig{
			{PLCName: "PRESS-1", TagName: "PRESS-1_COUNTER", TickInterval: time.Second, UOPPerTick: 1},
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	fake := NewFakeClient(ctx, cfg.Sim, clock.Real())

	// db=nil is safe: the WarLink poll loop does discovery only; reporting-point
	// polling (which touches the DB) is a separate loop not started here.
	mgr := plc.NewManager(nil, cfg.WarLink, cfg.PollRate, cfg.Counter.JumpThreshold, nopEmitter{}, fake)
	mgr.StartWarLinkPoller()
	defer mgr.StopWarLinkPoller()

	if !waitFor(2*time.Second, func() bool { return mgr.IsConnected("PRESS-1") }) {
		t.Fatal("manager never saw PRESS-1 as Connected via the fake handshake")
	}

	// The counter tag must be in the manager's cache (proves ListTags shape +
	// key-prefix stripping line up with applyTags/ReadTag). The poll marks the
	// PLC Connected and releases its lock before applyTags fills the cache, so
	// the tag lands a moment after IsConnected turns true: wait for it.
	var v any
	var err error
	if !waitFor(2*time.Second, func() bool {
		v, err = mgr.ReadTag("PRESS-1", "PRESS-1_COUNTER")
		return err == nil
	}) {
		t.Fatalf("ReadTag after handshake: %v", err)
	}
	if _, ok := toInt(v); !ok {
		t.Fatalf("cached tag value not numeric: %T(%v)", v, v)
	}
}

func waitFor(d time.Duration, cond func() bool) bool {
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if cond() {
			return true
		}
		time.Sleep(5 * time.Millisecond)
	}
	return cond()
}

func toInt(v any) (int64, bool) {
	switch n := v.(type) {
	case int64:
		return n, true
	case float64:
		return int64(n), true
	default:
		return 0, false
	}
}
