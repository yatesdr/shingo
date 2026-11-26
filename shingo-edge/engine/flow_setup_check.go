// flow_setup_check.go — the setup check (brief J, J4): a line whose old cart
// can never be set down without a person, said while the line is set up, as a
// note on the composer bar (flowWarnings' kind: a warning, never a refusal).

package engine

import (
	"shingoedge/domain"
)

// noSpotFindings is the setup check over a preview's steady state. It says
// nothing yet: TestPreviewFlow_TheSetupCheck pins what it should say, and is
// red until the walk is in.
func noSpotFindings(d flowDraft, steady []SteadyCell, loaders LoaderStore) []domain.NodeFinding {
	return nil
}
