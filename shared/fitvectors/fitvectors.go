// Package fitvectors holds the cases Core's plan fit is judged by: for every
// swap type, role and moment, and every floor, the whole swap as the Edge sends
// it, written from its step builders, and the plan an older Edge, which chose
// from its own copy of Core's bins, made of that floor. Core's test fits the
// first to the floor and compares it with the second. A tool change's cases hold
// the first alone: Core's test writes out what each floor wants.
package fitvectors

import (
	_ "embed"
	"encoding/json"
	"fmt"
)

//go:embed fit.json
var raw []byte

// Case is one swap on one floor.
type Case struct {
	Name string `json:"name"`
	// Shape is the swap type, with what tells its shapes apart after a slash:
	// who refills an index press, or no staging.
	Shape  string `json:"shape"`
	Role   string `json:"role"`
	Moment string `json:"moment"` // steady, changeover, tool change
	// Tool is a tool change's own setup, nil for the other two.
	Tool  *Tool `json:"tool,omitempty"`
	Floor Floor `json:"floor"`
	// Sent is the whole swap: the new bin from its source, its fetch naming the
	// kept spot.
	Sent []Leg `json:"sent"`
	// Edge is the plan the Edge made for this floor with a perfect copy, nil for
	// a tool change.
	Edge []Leg `json:"edge,omitempty"`
}

// Tool is a tool change at LINE, one position of the line. Its Shape is every
// swap type, and place in it, that sends this same plan.
type Tool struct {
	// Kind is what happens at the position:
	//   part changes
	//   same part, new bin
	//   same part, out and back
	//   new position, only the entering style's
	//   position dropped, only the leaving style's
	Kind string `json:"kind"`
	// Held is where the new bin waits for Tooling done: staging (IN-STG), spot
	// (SPOT) or source; blank where none comes.
	Held string `json:"held,omitempty"`
	// Keeps is which styles keep a spare on SPOT: both, leaving, entering; blank
	// for neither.
	Keeps string `json:"keeps,omitempty"`
	// Markets is one, where every bin comes from IN and goes to IN, or two, where
	// the leaving style's come from OUT and every old bin goes there.
	Markets string `json:"markets"`
}

// Floor is what stands where. Line is full or empty; Spot is the kept spot,
// none, right, wrong, bare or coming, and at a tool change also leaving (the
// leaving style's spare); Back is an index press's paired position, right,
// wrong, bare or coming, blank for a swap that has none.
type Floor struct {
	Line string `json:"line"`
	Spot string `json:"spot"`
	Back string `json:"back,omitempty"`
}

// Leg is one order. Plain marks a retrieve or a move, shown as the two steps it
// makes.
type Leg struct {
	Payload string          `json:"payload,omitempty"`
	Plain   bool            `json:"plain,omitempty"`
	Steps   json.RawMessage `json:"steps"`
}

// Cases is the checked-in file, decoded.
func Cases() ([]Case, error) {
	var out []Case
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("fitvectors: %w", err)
	}
	return out, nil
}

// Raw is the checked-in file as bytes, for the Edge's staleness check.
func Raw() []byte { return raw }
