package www

import (
	"testing"

	"shingo/protocol"
)

// handlers_process_nodes_guard_test.go — coreNodeNameIsUnknown, the check of a
// core node name written on this Edge against Core's node set (its doc says
// why the link is guarded, not constrained).

// TestMintGuard_RefusesANameCoreDoesNotHave is the guard.
func TestMintGuard_RefusesANameCoreDoesNotHave(t *testing.T) {
	t.Parallel()
	h, _ := newTestHandlers(t)
	h.engine.(*stubEngine).core = map[string]protocol.NodeInfo{
		"ALN_001": {},
		"SM_A.W1": {},
	}

	msg, unknown := h.coreNodeNameIsUnknown("ALN_009")
	if !unknown {
		t.Fatal("a name Core does not have was accepted. It is stored happily and only surfaces " +
			"later as an order that will not dispatch or a count written nowhere")
	}
	if msg == "" {
		t.Error("the refusal carries no message; a failure message names what to change")
	}
}

// TestMintGuard_AcceptsAKnownName is the regression half: the guard must not
// refuse the ordinary case, which is every legitimate configuration write.
func TestMintGuard_AcceptsAKnownName(t *testing.T) {
	t.Parallel()
	h, _ := newTestHandlers(t)
	h.engine.(*stubEngine).core = map[string]protocol.NodeInfo{"ALN_001": {}}

	if _, unknown := h.coreNodeNameIsUnknown("ALN_001"); unknown {
		t.Error("a node Core DOES have was refused — this guard sits on the configuration path " +
			"every process node is created through")
	}
}

// TestMintGuard_AcceptsAGroupChildByItsBareName pins the fallback.
//
// Core sends group children as "Group.CHILD" for display and the rest of Edge
// keys on the bare child name (see bareNodeName). Without this arm the guard
// would refuse every group-child node — which is most of a supermarket — and the
// refusal would look like a Core sync problem rather than a spelling rule.
func TestMintGuard_AcceptsAGroupChildByItsBareName(t *testing.T) {
	t.Parallel()
	h, _ := newTestHandlers(t)
	h.engine.(*stubEngine).core = map[string]protocol.NodeInfo{"SM_A.W1": {}}

	if _, unknown := h.coreNodeNameIsUnknown("W1"); unknown {
		t.Error("a group child was refused by its bare name. Core sends 'Group.CHILD' for display " +
			"and the runtime keys on the child; refusing here would reject most of a supermarket")
	}
}

// TestMintGuard_EmptyCoreListDoesNotRefuse: a check must know whether it had
// the input to check. An empty node set is not evidence that a name is wrong:
// it means Core has not been heard from (a fresh Edge, a restart, a Kafka
// gap), which is when somebody is most likely configuring nodes, and a refusal
// would blame the operator's spelling for a wire problem.
//
// MUTATION: drop the len(known) == 0 arm and this fails — every configuration
// write on an Edge that has not yet heard from Core is refused.
func TestMintGuard_EmptyCoreListDoesNotRefuse(t *testing.T) {
	t.Parallel()
	h, _ := newTestHandlers(t)
	h.engine.(*stubEngine).core = map[string]protocol.NodeInfo{}

	if _, unknown := h.coreNodeNameIsUnknown("ANYTHING_AT_ALL"); unknown {
		t.Error("the guard refused while it had NOTHING to check against. An empty node set means " +
			"Core has not been heard from, not that the name is wrong — and absence of data must " +
			"never render as a finding")
	}
}
