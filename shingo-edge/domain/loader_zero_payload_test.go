package domain

import (
	"strings"
	"testing"

	"shingo/protocol/testutil"
)

// loader_zero_payload_test.go — what "a shared_window loader with no payloads"
// means, for each role.
//
// A shared window's payload set is what it can be offered: the unloader sweep
// offers PayloadSet() (so an empty set offers nothing and reads nothing —
// engine TestUnloaderSweep_ZeroPayloadSharedWindow_ZeroReads), LoaderForPayload asks
// ServesPayload, and the board lists LoadablePayloadCodesAt.

// TestSharedWindowZeroPayloads_ByRole: the constructor's answer for each role.
// A loader stages empties for a payload, so a plain produce loader still needs
// one. One that acts as an unloader may declare none — a consume loader, or
// the stage 2 of a two-stage unloader (TakesBare), a produce loader — and then
// serves no payload at all, not even the blank one.
func TestSharedWindowZeroPayloads_ByRole(t *testing.T) {
	t.Parallel()
	windows := []Window{{Node: "UNL-W1"}}

	l, err := NewSharedWindowLoader("loader:ZP-produce", RoleProduce, ReplenishmentOperator, windows, nil)
	if err == nil {
		t.Errorf("produce shared_window with zero payloads built %+v; want the constructor to refuse it", l)
	} else if !strings.Contains(err.Error(), "shared_window needs at least one payload") {
		t.Errorf("produce zero-payload error = %q, want the at-least-one-payload refusal", err)
	}

	// A stage 2 (TakesBare) is a produce loader that may declare no payloads,
	// and acts as an unloader: built.
	s2, err := NewSharedWindowLoader("loader:ZP-stage2", RoleProduce, ReplenishmentOperator, windows, nil, WithTakesBare(true))
	if err != nil {
		t.Fatalf("produce stage 2 (takes bare) with zero payloads: %v; want it built", err)
	}
	if !s2.ActsAsUnloader() || s2.ServesPayload("") {
		t.Errorf("stage 2: ActsAsUnloader = %v, ServesPayload(\"\") = %v; want true, false", s2.ActsAsUnloader(), s2.ServesPayload(""))
	}

	u, err := NewSharedWindowLoader("loader:ZP-consume", RoleConsume, ReplenishmentOperator, windows, nil)
	if err != nil {
		t.Fatalf("consume shared_window with zero payloads: %v; want it built", err)
	}
	if n := len(u.PayloadSet()); n != 0 {
		t.Errorf("PayloadSet has %d entries, want 0", n)
	}
	if n := len(u.LoadablePayloadCodesAt("UNL-W1")); n != 0 {
		t.Errorf("LoadablePayloadCodesAt has %d entries, want 0", n)
	}
	for _, p := range []PayloadCode{"", "PART-A"} {
		if u.ServesPayload(p) {
			t.Errorf("ServesPayload(%q) = true, want false", p)
		}
	}
}

// TestSharedWindow_BlankPayloadReads: how a shared loader answers the blank
// payload. ServesPayload("") is false (the set never holds ""); the
// payload-agnostic stage that targets the windows anyway is Core's
// (loaders.DeliveryTargets).
func TestSharedWindow_BlankPayloadReads(t *testing.T) {
	t.Parallel()
	l, err := NewSharedWindowLoader("loader:BP", RoleConsume, ReplenishmentOperator,
		[]Window{{Node: "UNL-W1"}}, []PayloadCode{"PART-A"})
	testutil.MustNoErr(t, err, "build")
	if l.ServesPayload("") {
		t.Error(`ServesPayload("") = true, want false`)
	}
	if l.ServesPayload("PART-Z") {
		t.Error("ServesPayload for an unserved payload = true, want false")
	}
}
