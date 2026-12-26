// Package askbridge is the table the Edge's test bridges carry asks with: the
// kinds a test's stub Core answers over HTTP, and the path of the machine door
// each is posted to (Core answers each act through that door's one body,
// www.Doors, so the stub's answer to the path is Core's answer to the ask).
// The engine's and www's bridges (core_bridge_test.go in each) read it. Its
// keys are kinds in protocol.AskKinds.
// PIN: TestAskKinds_EveryKindIsSentAndDeclared
package askbridge

import (
	"encoding/json"

	"shingo/protocol"
)

// Paths is the bridged kinds, each with its door's path.
var Paths = map[string]string{
	protocol.AskBinLoad:     "/api/telemetry/bin-load",
	protocol.AskBinPush:     "/api/telemetry/bin-push",
	protocol.AskBinCount:    "/api/telemetry/bin-count",
	protocol.AskBinClear:    "/api/telemetry/bin-clear",
	protocol.AskQualityHold: "/api/telemetry/bin-quality-hold",
	protocol.AskClearHome:   "/api/telemetry/clear-home",
}

// WithTrip is a stub's accept of a LOAD, a CLEAR or a PUSH with a trip out of
// the window in it (sent_order), for a stub that says nothing of one: Core names
// the trip or why there is none (no_trip), and a stub about something else need
// not. One that has either key is left as it is, an older Core's blanks too.
func WithTrip(kind string, raw []byte) []byte {
	if kind != protocol.AskBinLoad && kind != protocol.AskBinClear && kind != protocol.AskBinPush {
		return raw
	}
	var body map[string]any
	if json.Unmarshal(raw, &body) != nil || body == nil {
		return raw
	}
	for _, said := range []string{"sent_order", "no_trip"} {
		if _, ok := body[said]; ok {
			return raw
		}
	}
	body["sent_order"] = "a-stubs-trip"
	out, err := json.Marshal(body)
	if err != nil {
		return raw
	}
	return out
}

// IsAsk reports whether an outbox row's msg_type is an ask's: a question's or
// a kept press's.
func IsAsk(msgType string) bool {
	return msgType == protocol.SubjectEdgeAsk || msgType == protocol.OutboxPress
}

// Label is an outbox row as a test's list of a press's messages names it: the
// row's msg_type, and for an ask its kind.
func Label(msgType string, payload []byte) string {
	var env protocol.Envelope
	var data protocol.Data
	var ask protocol.EdgeAsk
	if !IsAsk(msgType) || json.Unmarshal(payload, &env) != nil ||
		json.Unmarshal(env.Payload, &data) != nil || json.Unmarshal(data.Body, &ask) != nil {
		return msgType
	}
	return "ask " + ask.Kind
}
