// Package fedshape holds the case table for one shape question both sides ask:
// is a claim a press fed from behind? Its paired position is set and is no
// core node of a claim of the same process and style, so the press draws its
// totes from the outside cart there. Core asks it in SQL (store/bins
// FedClaimSQL), the Edge in Go (domain.FedShape, SEND BACK's line). The shape
// is role-blind (the roles SEND BACK serves are domain.SendBackLine's) and
// mode-blind: the Edge's save stores no paired position on a mode that names
// none, so its mode-gated NodeClaim.DependentPositions answers every case the
// same. A new case names the mode the Edge saves it under in that test.
//
// PIN: TestFedClaimSQL_TheSharedShapeTable, TestFedShape_TheSharedShapeTable, TestFedShapeIsTheDependentPositions_ThroughTheSave
package fedshape

import (
	_ "embed"
	"encoding/json"
	"fmt"
)

//go:embed vectors.json
var raw []byte

// Claim is one claim of a case's process and running style.
type Claim struct {
	Node   string `json:"node"`
	Role   string `json:"role"`
	Paired string `json:"paired,omitempty"`
}

// Case is one process's running-style claims and the one asked about.
type Case struct {
	Name string `json:"name"`
	// Why this case exists. Read it before changing an expectation.
	Why    string  `json:"why"`
	Claims []Claim `json:"claims"`
	// Ask is the core node of the claim asked about.
	Ask     string `json:"ask"`
	WantFed bool   `json:"want_fed"`
}

// MustLoad returns the cases, panicking on a malformed file: the file is
// embedded, so a bad one is a build-time mistake.
func MustLoad() []Case {
	var out []Case
	if err := json.Unmarshal(raw, &out); err != nil {
		panic(fmt.Sprintf("fedshape: vectors.json: %v", err))
	}
	return out
}

// AskClaim returns the case's claim asked about.
func (c Case) AskClaim() Claim {
	for _, cl := range c.Claims {
		if cl.Node == c.Ask {
			return cl
		}
	}
	return Claim{}
}
