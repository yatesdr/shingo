// Package carriervectors holds the cases of the carrier rule, "may this part
// ride this bin" (protocol.MayRide), that both modules run through their own
// door to it: Core's Allowed Bin Types fence over bin-type ids
// (domain.BinTypeRule.Permits) and the Edge's rule over Core's catalog
// (partPermitsCarrier). The file is embedded, so a missing one is a compile
// error. ADDING A CASE: both modules must satisfy it. CHANGING an expected
// answer is a behaviour change to every pickup and every changeover plan.
//
// PIN: TestCarrierVectors_CoresFenceAgrees, TestCarrierVectors_TheEdgesRuleAgrees
package carriervectors

import (
	_ "embed"
	"encoding/json"
	"fmt"
)

//go:embed vectors.json
var raw []byte

// Case is one question: the carriers the part's catalog rows list, by code
// (null: the part has no rows; []: rows that name no carrier), the bin's
// type, and the answer.
type Case struct {
	Name string `json:"name"`
	// Why this case exists. Read it before changing an answer.
	Why      string   `json:"why"`
	Carriers []string `json:"carriers"`
	Carrier  string   `json:"carrier"`
	Rides    bool     `json:"rides"`
}

// Cases is the checked-in file, decoded; an error for a file with no case,
// which would pass every test that reads it.
func Cases() ([]Case, error) {
	var out []Case
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("carriervectors: %w", err)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("carriervectors: no case; an empty set would pass every test")
	}
	return out, nil
}
