// Package comingvectors holds the leg cases both modules read alike, written by
// the Edge from its step builders. vectors.json: every leg shape and the plain
// orders, with protocol.OrderPlacesBinAt at each node named (a plain order with
// Core's plan places at its delivery node alone; a complex row with no stored
// steps at every node); Core runs orders.CarrierComingTo and its window readers
// over them as stored rows, all but the projected row. rest.json (rest.go): each
// leg at every rest, with protocol.Arriving and Departed there. legs.json: legs
// vectors.json lacks, read by path by the Edge's tests and Core's cancel census.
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
