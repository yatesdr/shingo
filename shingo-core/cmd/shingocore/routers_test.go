package main

import (
	"testing"

	"shingo/protocol"
	"shingo/protocol/router"
	"shingo/protocol/testutil"
	"shingocore/asks"
	"shingocore/messaging"
	"shingocore/service"
)

// The two router tests are the boot assertions, where they fail cheaply (the
// routers.go header says why). Nil dependencies are deliberate: registration
// takes method values and invokes nothing, so the services never touch their
// nil *store.DB, and a table's completeness is a property of the wiring. A
// builder that calls into its dependencies while registering makes these
// panic, which is the right signal.

func testSubjectRouter(t *testing.T) *router.SubjectRouter {
	t.Helper()
	r, err := buildSubjectRouter(messaging.NewCoreDataService(nil, nil, service.EpochAnnounce{}), asks.New(nil, nil))
	testutil.MustNoErr(t, err, "buildSubjectRouter")
	return r
}

// TestSubjectRouter_CoversEveryInboundSubject is the seam-3 tripwire in its new
// home: protocol.CoreInboundSubjects() naming a subject that buildSubjectRouter
// does not register is a Core that will not boot.
func TestSubjectRouter_CoversEveryInboundSubject(t *testing.T) {
	t.Parallel()
	r := testSubjectRouter(t)
	for _, s := range protocol.CoreInboundSubjects() {
		if !r.Has(s) {
			t.Errorf("no handler registered for inbound subject %q — "+
				"add a router.RegisterSubject call in buildSubjectRouter", s)
		}
	}
}

// TestSubjectRouter_BucketLevelReplacesTheDelta: the pile level has a handler
// and the retired bucket delta has none, so an older Edge's delta is logged as
// unhandled instead of applied (Core deploys first, and counts no piles from
// that Edge until it updates).
func TestSubjectRouter_BucketLevelReplacesTheDelta(t *testing.T) {
	t.Parallel()
	r := testSubjectRouter(t)
	if !r.Has(protocol.SubjectLinesideBucketLevel) {
		t.Errorf("subject %q has no handler", protocol.SubjectLinesideBucketLevel)
	}
	if r.Has("inventory.lineside_bucket_delta") {
		t.Error("the retired inventory.lineside_bucket_delta still has a handler")
	}
}

// TestSubjectRouter_TheFloorsOldStreamIsDroppedSilently: the three subjects of
// the old count stream, which an Edge below the floor (v0.23.1 and older) still sends and
// protocol declares no longer, each have a handler, so Core drops them without
// logging one line per envelope as unhandled. The boot assertion does not
// cover them: they are not in CoreInboundSubjects. Spelled as the wire
// strings, as routers.go registers them.
func TestSubjectRouter_TheFloorsOldStreamIsDroppedSilently(t *testing.T) {
	t.Parallel()
	r := testSubjectRouter(t)
	for _, s := range []string{"inventory.bin_uop_delta", "production.ticks", "inventory.hold_dropped"} {
		if !r.Has(s) {
			t.Errorf("subject %q has no handler: a floor Edge's every %s would be logged as unhandled", s, s)
		}
	}
}

// TestSubjectRouter_DemandOriginIsWired names seam 3's subject on its own.
//
// The loop above would catch its absence too, but only for as long as
// SubjectDemandOrigin stays in CoreInboundSubjects() — and NN5's failure mode is
// precisely a three-part change landing in pieces. Deleting the entry from the
// LIST silences the loop while leaving Core unable to receive episode state; this
// assertion still fails. Verified red both ways: dropping the RegisterSubject
// call fails both tests, dropping only the CoreInboundSubjects() entry fails only
// this one.
func TestSubjectRouter_DemandOriginIsWired(t *testing.T) {
	t.Parallel()
	if !testSubjectRouter(t).Has(protocol.SubjectDemandOrigin) {
		t.Fatalf("subject %q has no handler — Core cannot receive demand episode state",
			protocol.SubjectDemandOrigin)
	}
	var found bool
	for _, s := range protocol.CoreInboundSubjects() {
		if s == protocol.SubjectDemandOrigin {
			found = true
		}
	}
	if !found {
		t.Errorf("subject %q is handled but absent from protocol.CoreInboundSubjects() — "+
			"the boot assertion and this test would both go quiet while Edge kept sending",
			protocol.SubjectDemandOrigin)
	}
}

// TestProtocolRouter_CoversEveryEnvelopeType is the second boot assertion, same
// treatment. protocol.AllTypes() includes the reply-channel types Core sends but
// never receives; those are registered as no-ops precisely so this check can stay
// exhaustive rather than carrying an exemption list that would rot.
func TestProtocolRouter_CoversEveryEnvelopeType(t *testing.T) {
	t.Parallel()
	r, err := buildProtocolRouter(
		messaging.NewCoreHandler(nil, nil, "test-station", "dispatch-topic", nil),
		testSubjectRouter(t),
		func(_ *protocol.Envelope, _ any, next func()) { next() },
		nil, // dataDbg is optional; the builder nil-guards it
	)
	testutil.MustNoErr(t, err, "buildProtocolRouter")
	for _, ty := range protocol.AllTypes() {
		if !r.Has(ty) {
			t.Errorf("no handler registered for envelope type %q — "+
				"add a router.Register call in buildProtocolRouter", ty)
		}
	}
}
