//go:build docker

package middleware_test

import (
	"testing"

	"shingo/protocol"
	"shingocore/internal/testdb"
	"shingocore/messaging/middleware"
)

// TestInboxDedup_DuplicateReplay_DroppedSecondCall pins that the same
// envelope ID through the middleware twice runs next() once: the first call
// writes its inbox row after next() returns, and the second call's read
// (InboundSeen) finds it.
func TestInboxDedup_DuplicateReplay_DroppedSecondCall(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	mw := middleware.NewInboxDedup(db, nil, nil)

	env := &protocol.Envelope{
		ID:   "test-dedup-1",
		Type: protocol.TypeOrderRequest,
		Src:  protocol.Address{Role: protocol.RoleEdge, Station: "edge.1"},
		Dst:  protocol.Address{Role: protocol.RoleCore, Station: "core"},
	}

	calls := 0
	next := func() { calls++ }

	mw(env, protocol.TypeOrderRequest, next)
	mw(env, protocol.TypeOrderRequest, next)

	if calls != 1 {
		t.Errorf("middleware forwarded %d times for duplicate envelope; want 1", calls)
	}
}

// TestInboxDedup_EmptyEnvelopeID_AlwaysForwards pins that an envelope with no
// ID forwards every time and touches no inbox row, so an envelope built in
// process (a test, a CLI harness) passes without claiming a uniqueness it
// lacks. db is nil because that path never reads it.
func TestInboxDedup_EmptyEnvelopeID_AlwaysForwards(t *testing.T) {
	t.Parallel()
	mw := middleware.NewInboxDedup(nil, nil, nil)

	env := &protocol.Envelope{
		ID:   "",
		Type: protocol.TypeOrderCancel,
		Src:  protocol.Address{Role: protocol.RoleEdge, Station: "edge.1"},
	}

	calls := 0
	next := func() { calls++ }

	mw(env, protocol.TypeOrderCancel, next)
	mw(env, protocol.TypeOrderCancel, next)
	mw(env, protocol.TypeOrderCancel, next)

	if calls != 3 {
		t.Errorf("middleware forwarded %d times for empty-ID envelope; want 3", calls)
	}
}

// TestInboxDedup_NilEnvelope_AlwaysForwards pins that a nil envelope forwards.
func TestInboxDedup_NilEnvelope_AlwaysForwards(t *testing.T) {
	t.Parallel()
	mw := middleware.NewInboxDedup(nil, nil, nil)

	calls := 0
	next := func() { calls++ }

	mw(nil, protocol.TypeOrderCancel, next)
	if calls != 1 {
		t.Errorf("middleware did not forward for nil envelope; want 1 call, got %d", calls)
	}
}

// TestInboxDedup_DistinctIDs_BothForward verifies the dedup keys on
// envelope ID specifically, not on Type or Src — two envelopes with
// different IDs but same Type both forward.
func TestInboxDedup_DistinctIDs_BothForward(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)
	mw := middleware.NewInboxDedup(db, nil, nil)

	calls := 0
	next := func() { calls++ }

	env1 := &protocol.Envelope{
		ID: "dedup-distinct-1", Type: protocol.TypeOrderRequest,
		Src: protocol.Address{Role: protocol.RoleEdge, Station: "edge.1"},
	}
	env2 := &protocol.Envelope{
		ID: "dedup-distinct-2", Type: protocol.TypeOrderRequest,
		Src: protocol.Address{Role: protocol.RoleEdge, Station: "edge.1"},
	}

	mw(env1, protocol.TypeOrderRequest, next)
	mw(env2, protocol.TypeOrderRequest, next)

	if calls != 2 {
		t.Errorf("middleware forwarded %d times for distinct IDs; want 2", calls)
	}
}

// TestInboxDedup_DuplicateLogged pins that a duplicate replay is logged
// through dbg when one is given, captured by a closure rather than the
// global log writer.
func TestInboxDedup_DuplicateLogged(t *testing.T) {
	t.Parallel()
	db := testdb.Open(t)

	var logs []string
	mw := middleware.NewInboxDedup(db, nil, func(format string, args ...any) {
		logs = append(logs, format)
	})

	env := &protocol.Envelope{
		ID: "dedup-log-1", Type: protocol.TypeOrderRequest,
		Src: protocol.Address{Role: protocol.RoleEdge, Station: "edge.1"},
	}

	mw(env, protocol.TypeOrderRequest, func() {})
	mw(env, protocol.TypeOrderRequest, func() {})

	if len(logs) != 1 {
		t.Errorf("expected 1 dup-log line on second call; got %d (logs: %v)", len(logs), logs)
	}
}
