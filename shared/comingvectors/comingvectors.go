// Package comingvectors holds the checked-in cases for "a carrier is coming to
// X" across the wire: every leg shape the Edge's step builders write, and the
// plain orders, each with its protocol.OrderPlacesBinAt answer at every node
// it names. Two more say the type decides, not the steps: a plain order
// carrying Core's persisted plan places at its delivery node alone, and a
// complex row with no stored steps (projected down) places at every node.
// The Edge writes the file from its builders and runs its readers over it;
// Core runs orders.CarrierComingTo and its window readers over stored rows,
// but the projected row, which it never holds. Steps stay as built JSON.
//
// PIN: TestComingVectors_AreTheBuildersShapes, TestComingVectors_TheEdgesReadersAgree, TestComingVectors_CoreAgreesOverStoredRows, TestComingVectors_TheWindowReadersAgree
package comingvectors

import (
	_ "embed"
	"encoding/json"
	"fmt"
)

//go:embed vectors.json
var raw []byte

// Case is one leg: its shape's name, how it is stored (its order type, its
// steps, its delivery node) and, for every node it is asked at (each node it
// names; the projected row one more), whether it leaves a carrier there.
type Case struct {
	Name         string          `json:"name"`
	OrderType    string          `json:"order_type"`
	Steps        json.RawMessage `json:"steps,omitempty"`
	DeliveryNode string          `json:"delivery_node,omitempty"`
	Places       map[string]bool `json:"places"`
}

// Cases is the checked-in file, decoded.
func Cases() ([]Case, error) {
	var out []Case
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("comingvectors: %w", err)
	}
	return out, nil
}

// Raw is the checked-in file as bytes, for the Edge's staleness check.
func Raw() []byte { return raw }
