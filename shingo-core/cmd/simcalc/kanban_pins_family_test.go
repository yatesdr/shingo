package main

import (
	"encoding/json"
	"os"
	"testing"

	"shingo/protocol/testutil"
	"shingocore/plantspec"
)

// kanban_pins_family_test.go — the one truth table at simcalc: a plant file's families,
// never a size it re-measures. Prediction: PINS.md, "BRIEF v5".

// pinFamilyPlant states the table as a plant file does.
func pinFamilyPlant(types map[string]struct {
	Family    string     `json:"family"`
	Footprint *[]float64 `json:"footprint"`
}) *plantspec.Plant {
	p := &plantspec.Plant{}
	members := map[string][]string{}
	for code, ty := range types {
		p.BinTypes = append(p.BinTypes, code)
		members[ty.Family] = append(members[ty.Family], code)
	}
	for family, codes := range members {
		p.CarrierFamilies = append(p.CarrierFamilies, plantspec.CarrierFamily{Code: family, Types: codes})
	}
	return p
}

func TestKanbanPin_SimcalcReadsTheFamilyTable(t *testing.T) {
	raw, err := os.ReadFile("../../kanban/testdata/same_family.json")
	testutil.MustNoErr(t, err, "")
	var table struct {
		Types map[string]struct {
			Family    string     `json:"family"`
			Footprint *[]float64 `json:"footprint"`
		} `json:"types"`
		Cases []struct {
			Cart, Asked string
			Same        bool
		} `json:"cases"`
	}
	testutil.MustNoErr(t, json.Unmarshal(raw, &table), "")
	v := newKanbanView(pinFamilyPlant(table.Types))
	for _, c := range table.Cases {
		if same := v.familyOf[c.Cart] == v.familyOf[c.Asked]; same != c.Same {
			t.Errorf("%s and %s: simcalc says one family %v, the table says %v", c.Cart, c.Asked, same, c.Same)
		}
	}
}
