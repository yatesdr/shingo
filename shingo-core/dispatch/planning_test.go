package dispatch

import (
	"encoding/json"
	"testing"

	"shingo/protocol"
	"shingo/protocol/testutil"
	"shingocore/store/audit"
	"shingocore/store/orders"
)

// TestExtractRemainingUOP_NilEnvelope verifies that a nil envelope returns nil.
func TestExtractRemainingUOP_NilEnvelope(t *testing.T) {
	t.Parallel()
	got := extractRemainingUOP(nil)
	if got != nil {
		t.Errorf("expected nil, got %v", *got)
	}
}

// TestExtractRemainingUOP_EmptyPayload verifies that an empty payload returns nil.
func TestExtractRemainingUOP_EmptyPayload(t *testing.T) {
	t.Parallel()
	env := &protocol.Envelope{}
	got := extractRemainingUOP(env)
	if got != nil {
		t.Errorf("expected nil, got %v", *got)
	}
}

// TestExtractRemainingUOP_NoField verifies that an envelope without remaining_uop returns nil.
func TestExtractRemainingUOP_NoField(t *testing.T) {
	t.Parallel()
	body, _ := json.Marshal(&protocol.OrderRequest{
		OrderUUID: "test",
		OrderType: "move",
		Quantity:  1,
	})
	env := orderRequestEnvelope(t, body)

	got := extractRemainingUOP(env)
	if got != nil {
		t.Errorf("expected nil (field not set), got %v", *got)
	}
}

// TestExtractRemainingUOP_Zero verifies extraction of remaining_uop=0 (full depletion).
func TestExtractRemainingUOP_Zero(t *testing.T) {
	t.Parallel()
	zero := 0
	body, _ := json.Marshal(&protocol.OrderRequest{
		OrderUUID:    "test-zero",
		OrderType:    "move",
		Quantity:     1,
		RemainingUOP: &zero,
	})
	env := orderRequestEnvelope(t, body)

	got := extractRemainingUOP(env)
	if got == nil {
		t.Fatal("expected non-nil for remaining_uop=0")
	}
	if *got != 0 {
		t.Errorf("remaining_uop = %d, want 0", *got)
	}
}

// TestExtractRemainingUOP_Positive verifies extraction of remaining_uop>0 (partial consumption).
func TestExtractRemainingUOP_Positive(t *testing.T) {
	t.Parallel()
	partial := 42
	body, _ := json.Marshal(&protocol.OrderRequest{
		OrderUUID:    "test-partial",
		OrderType:    "move",
		Quantity:     1,
		RemainingUOP: &partial,
	})
	env := orderRequestEnvelope(t, body)

	got := extractRemainingUOP(env)
	if got == nil {
		t.Fatal("expected non-nil for remaining_uop=42")
	}
	if *got != 42 {
		t.Errorf("remaining_uop = %d, want 42", *got)
	}
}

// TestExtractRemainingUOP_MalformedJSON verifies that malformed JSON returns nil gracefully.
func TestExtractRemainingUOP_MalformedJSON(t *testing.T) {
	t.Parallel()
	env := &protocol.Envelope{Payload: []byte(`{invalid`)}
	got := extractRemainingUOP(env)
	if got != nil {
		t.Errorf("expected nil for malformed JSON, got %v", *got)
	}
}

// orderRequestEnvelope is an order request's envelope as the Edge builds it:
// protocol.NewEnvelope marshals the OrderRequest straight into the payload.
func orderRequestEnvelope(t *testing.T, body []byte) *protocol.Envelope {
	t.Helper()
	env, err := protocol.NewEnvelope(protocol.TypeOrderRequest, protocol.Address{Station: "edge.test"},
		protocol.Address{Station: "core"}, json.RawMessage(body))
	testutil.MustNoErr(t, err, "envelope")
	return env
}

// TestExtractRemainingUOP_ADataWrapperIsNotAnOrderRequest: the shape this used
// to read (an order request inside a data-channel wrapper) is not one the Edge
// sends, and its count is not taken for an order request's.
func TestExtractRemainingUOP_ADataWrapperIsNotAnOrderRequest(t *testing.T) {
	t.Parallel()
	n := 7
	body, _ := json.Marshal(&protocol.OrderRequest{OrderUUID: "wrapped", RemainingUOP: &n})
	payload, _ := json.Marshal(protocol.Data{Body: body})
	if got := extractRemainingUOP(&protocol.Envelope{Payload: payload}); got != nil {
		t.Errorf("a Data-wrapped body read as the request's count: %d", *got)
	}
}

// TestCountRow_TheRequestsRowUnderItsStation: a move's count names the row of
// its station's log it stands at from the request (extractCountRow) to the
// order's claim (countRowOf): row 3 of era 1 under the order's station; none
// for a request naming no row (an older Edge's) or a malformed one, or for an
// order with no count.
func TestCountRow_TheRequestsRowUnderItsStation(t *testing.T) {
	t.Parallel()
	n := 42
	body, err := json.Marshal(&protocol.OrderRequest{OrderUUID: "row", RemainingUOP: &n, LogEra: 1, LogID: 3})
	testutil.MustNoErr(t, err, "the request")
	if era, id := extractCountRow(orderRequestEnvelope(t, body)); era != 1 || id != 3 {
		t.Errorf("the request's row read as %d/%d, want 1/3", era, id)
	}
	old, err := json.Marshal(&protocol.OrderRequest{OrderUUID: "old", RemainingUOP: &n})
	testutil.MustNoErr(t, err, "an older Edge's request")
	for name, env := range map[string]*protocol.Envelope{"nil": nil, "an older Edge's": orderRequestEnvelope(t, old),
		"malformed": {Payload: []byte(`{"log_era":`)}} {
		if era, id := extractCountRow(env); era != 0 || id != 0 {
			t.Errorf("%s: read row %d/%d, want none", name, era, id)
		}
	}
	o := &orders.Order{StationUID: "edge.line", RemainingUOP: &n, RemainingUOPLogEra: 1, RemainingUOPLogID: 3}
	if got := countRowOf(o); got == nil || *got != (audit.LogAnchor{Station: "edge.line", Era: 1, ID: 3}) {
		t.Errorf("the order's row is %+v, want edge.line's row 3 of era 1", got)
	}
	for name, o := range map[string]*orders.Order{
		"no count": {StationUID: "edge.line", RemainingUOPLogEra: 1, RemainingUOPLogID: 3},
		"no row":   {StationUID: "edge.line", RemainingUOP: &n},
	} {
		if got := countRowOf(o); got != nil {
			t.Errorf("%s: the order names row %+v, want none", name, got)
		}
	}
}
