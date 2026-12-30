package dispatch

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"reflect"
	"testing"

	"shingo/protocol"
	"shingocore/dispatch/binresolver"
	"shingocore/service"
	"shingocore/store/bins"
	"shingocore/store/nodes"
)

// makeBuriedError synthesizes a *BuriedError for the classifier tests
// below. Tests do not exercise the resolver itself — they only need a
// typed error that wraps the ErrBuried sentinel.
func makeBuriedError(binID, laneID int64, slotName string) *binresolver.BuriedError {
	return &binresolver.BuriedError{
		Bin:    &bins.Bin{ID: binID},
		Slot:   &nodes.Node{ID: 7, Name: slotName},
		LaneID: laneID,
	}
}

// TestClassifyResolutionError_AllShapes is a table over every resolver error shape:
// each maps to its ResolutionErrorClass, the contract that lets complex intake and
// simple retrieve route through one classifier.
func TestClassifyResolutionError_AllShapes(t *testing.T) {
	t.Parallel()
	be := makeBuriedError(6, 27, "Cell_9")
	se := &binresolver.StructuralError{
		Group:   "ASRS_Lane_Test",
		Payload: "P1",
		Reason:  "group has no enabled child nodes",
	}

	cases := []struct {
		name      string
		err       error
		wantClass ResolutionErrorClass
		wantTyped bool // does this class carry a typed payload?
		wantKind  capacityKind
	}{
		{"nil", nil, ResolutionOK, false, capacityUnknown},
		{"buried direct", be, ResolutionBuried, true, capacityUnknown},
		{"buried wrapped", fmt.Errorf("step 0: %w", fmt.Errorf("cannot resolve group X: %w", be)), ResolutionBuried, true, capacityUnknown},
		{"structural", se, ResolutionStructural, true, capacityUnknown},
		{"structural wrapped", fmt.Errorf("step 1: %w", se), ResolutionStructural, true, capacityUnknown},
		// Capacity shapes now carry a typed kind so the caller can pick its queue
		// code (waiting_for_slot vs waiting_for_material) without re-sniffing the
		// substring. Slot-shaped = a saturated dropoff group.
		{"capacity slot", errors.New("no available slot in node group ASRS"), ResolutionCapacity, true, capacitySlot},
		// A missing payload bin is a material shortage in the source group, not a
		// dropoff-capacity problem.
		{"capacity payload is material, not slot", errors.New("no bin of requested payload in node group ASRS"), ResolutionCapacity, true, capacityPayload},
		{"capacity wrapped", fmt.Errorf("step 0: cannot resolve group ASRS: %w", errors.New("no available slot in node group ASRS")), ResolutionCapacity, true, capacitySlot},
		// Produce-side empty-fetch duals: a dry empty pool is sourceable-eventually
		// (an empty returns), so it must QUEUE like the full pair, not terminal-reject.
		// Bin-shaped = a dry empty-fetch pool. The first wraps the resolver's
		// sql.ErrNoRows (resolveStepNode's step.Empty branch); the second is the
		// clean nil-bin shape.
		{"capacity empty dry pool", fmt.Errorf("cannot resolve empty in group %s: %w", "SYN_MARKET", errors.New("sql: no rows in result set")), ResolutionCapacity, true, capacityBin},
		{"capacity empty none", errors.New("no empty carrier in group SYN_MARKET"), ResolutionCapacity, true, capacityBin},
		{"capacity empty wrapped", fmt.Errorf("step 3: %w", fmt.Errorf("cannot resolve empty in group %s: %w", "SYN_MARKET", errors.New("sql: no rows in result set"))), ResolutionCapacity, true, capacityBin},
		{"transient list children", fmt.Errorf("list children of NGRP: %w", driver.ErrBadConn), ResolutionTransient, false, capacityUnknown},
		{"transient in a full group's words", fmt.Errorf("no available slot in node group ASRS: %w", driver.ErrBadConn), ResolutionTransient, false, capacityUnknown},
		{"transient in a dry pool's words", fmt.Errorf("cannot resolve empty in group SYN_MARKET: %w", context.DeadlineExceeded), ResolutionTransient, false, capacityUnknown},
		{"fatal unknown", errors.New("something else entirely"), ResolutionFatal, false, capacityUnknown},
	}
	for _, c := range cases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			class, payload := classifyResolutionError(c.err)
			if class != c.wantClass {
				t.Errorf("class = %v, want %v (err=%v)", class, c.wantClass, c.err)
			}
			if c.wantTyped && payload == nil {
				t.Errorf("class %v must carry typed payload; got nil", class)
			}
			if !c.wantTyped && payload != nil {
				t.Errorf("class %v should have nil payload; got %T", class, payload)
			}
			// Capacity carries a typed detail; assert the kind so a mis-routed
			// substring (slot text tagged bin, or vice versa) fails loudly.
			if class == ResolutionCapacity {
				d, ok := payload.(*capacityDetail)
				if !ok {
					t.Fatalf("ResolutionCapacity payload is %T, want *capacityDetail", payload)
				}
				if d.Kind != c.wantKind {
					t.Errorf("capacity kind = %v, want %v", d.Kind, c.wantKind)
				}
			}
		})
	}
}

// TestClassifyResolutionError_ChainWalking replaces
// TestErrorsIs_ErrBuried_ThroughWrapping (v5-era). Locks in that the
// classifier walks any number of fmt.Errorf wraps (resolveComplexSteps
// adds "step N:" and resolveStepNode adds "cannot resolve group X:").
// The buried payload extracted from the wrapped error must carry the
// original bin/lane fields.
func TestClassifyResolutionError_ChainWalking(t *testing.T) {
	t.Parallel()
	be := makeBuriedError(6, 27, "Cell_9")
	wrapped := fmt.Errorf("step 0: %w", fmt.Errorf("cannot resolve group ASRS_Lane_Test: %w", be))

	class, payload := classifyResolutionError(wrapped)
	if class != ResolutionBuried {
		t.Fatalf("class = %v, want ResolutionBuried", class)
	}
	got, ok := payload.(*binresolver.BuriedError)
	if !ok {
		t.Fatalf("payload type = %T, want *BuriedError", payload)
	}
	if got.Bin.ID != be.Bin.ID || got.LaneID != be.LaneID {
		t.Errorf("extracted BuriedError mismatch: got bin=%d lane=%d, want bin=%d lane=%d",
			got.Bin.ID, got.LaneID, be.Bin.ID, be.LaneID)
	}
}

// TestEmptyBinsOnly pins the empty-carrier filter used by ApplyComplexPlan on a
// produce node's empty pickup leg. BinUnavailableReason accepts both an empty
// and a payload-matching full, so the claim path must pre-filter to empties —
// otherwise a full of the part could be claimed and delivered to the press.
func TestEmptyBinsOnly(t *testing.T) {
	t.Parallel()
	full := &bins.Bin{ID: 1, Label: "FULL", PayloadCode: "PART-A"}
	empty1 := &bins.Bin{ID: 2, Label: "EMPTY-1", PayloadCode: ""}
	empty2 := &bins.Bin{ID: 3, Label: "EMPTY-2", PayloadCode: ""}

	got := binresolver.EmptyBinsOnly([]*bins.Bin{full, empty1, full, empty2})
	if len(got) != 2 {
		t.Fatalf("binresolver.EmptyBinsOnly returned %d bins, want 2 (the empties)", len(got))
	}
	for _, b := range got {
		if b.PayloadCode != "" {
			t.Errorf("binresolver.EmptyBinsOnly returned a payload-bearing bin %d (%s)", b.ID, b.Label)
		}
	}

	if n := len(binresolver.EmptyBinsOnly([]*bins.Bin{full})); n != 0 {
		t.Errorf("binresolver.EmptyBinsOnly([full]) returned %d, want 0", n)
	}
	if n := len(binresolver.EmptyBinsOnly(nil)); n != 0 {
		t.Errorf("binresolver.EmptyBinsOnly(nil) returned %d, want 0", n)
	}
}

// TestClassifyResolutionError_CarriesGroupAndStep pins the context the capacity
// payload recovers from the resolver's untyped error text: the group, to name the
// right location, and the step index, to say which leg of a multi-step order is
// blocked.
func TestClassifyResolutionError_CarriesGroupAndStep(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		err       error
		wantGroup string
		wantStep  int
		wantHas   bool
	}{
		{
			name: "springfield shape — group and step both recovered",
			err: fmt.Errorf("step 0: cannot resolve group AMR Supermarket: %w",
				errors.New("no bin of requested payload in node group AMR Supermarket")),
			wantGroup: "AMR Supermarket",
			wantStep:  0,
			wantHas:   true,
		},
		{
			name:      "unwrapped — group only, no step",
			err:       errors.New("no available slot in node group ASRS"),
			wantGroup: "ASRS",
			wantHas:   false,
		},
		{
			name: "later step index",
			err: fmt.Errorf("step 3: cannot resolve group SYN_MARKET: %w",
				errors.New("no empty carrier in group SYN_MARKET")),
			wantStep: 3,
			wantHas:  true,
		},
	}

	for _, c := range cases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			class, payload := classifyResolutionError(c.err)
			if class != ResolutionCapacity {
				t.Fatalf("class = %v, want ResolutionCapacity", class)
			}
			d, ok := payload.(*capacityDetail)
			if !ok {
				t.Fatalf("payload is %T, want *capacityDetail", payload)
			}
			if c.wantGroup != "" && d.Group != c.wantGroup {
				t.Errorf("Group = %q, want %q", d.Group, c.wantGroup)
			}
			if d.HasStep != c.wantHas {
				t.Errorf("HasStep = %v, want %v", d.HasStep, c.wantHas)
			}
			if c.wantHas && d.Step != c.wantStep {
				t.Errorf("Step = %d, want %d", d.Step, c.wantStep)
			}
		})
	}
}

// TestLogRowFence_TheRowItNamesWithNoStreamPosition: a release with no AsOf
// that names its RELEASE's row is fenced at that row under the envelope's
// sender, with no stream position; one with an AsOf, with no row or with no
// envelope has no such fence, and keeps the stream's fence or the bump.
func TestLogRowFence_TheRowItNamesWithNoStreamPosition(t *testing.T) {
	t.Parallel()
	show := func(f *service.ReleaseFence) string {
		if f == nil || f.Log == nil {
			return fmt.Sprintf("%+v", f)
		}
		return fmt.Sprintf("%+v at row %+v", *f, *f.Log)
	}
	env := &protocol.Envelope{Src: protocol.Address{Role: protocol.RoleEdge, Station: "edge-a.line"}}
	row := &protocol.UOPDisposition{Kind: protocol.DispositionReleasePartial, Count: 10, LogEra: 2, LogID: 7}
	got := logRowFence(env, &protocol.OrderRelease{Disposition: row})
	want := &service.ReleaseFence{Station: "edge-a.line", Log: &service.LogAnchor{Station: "edge-a.line", Era: 2, ID: 7}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("a release at row 7 of era 2 with no AsOf: fence %s, want %s", show(got), show(want))
	}
	for name, c := range map[string]struct {
		env *protocol.Envelope
		p   *protocol.OrderRelease
	}{
		"an AsOf":        {env, &protocol.OrderRelease{Disposition: row, AsOf: &protocol.ReleaseFence{BinID: 1, Epoch: 1}}},
		"no row":         {env, &protocol.OrderRelease{Disposition: &protocol.UOPDisposition{Kind: protocol.DispositionReleasePartial, Count: 10}}},
		"no disposition": {env, &protocol.OrderRelease{}},
		"no envelope":    {nil, &protocol.OrderRelease{Disposition: row}},
	} {
		if f := logRowFence(c.env, c.p); f != nil {
			t.Errorf("%s: fence %s, want none", name, show(f))
		}
	}
}
