//go:build !sim

package engine

// pollBegun and pollEnded are empty in a production build: the counted poll
// tells no rig anything (sim_poll_rig.go is the sim build's).
// PIN: TestProductionBuild_TheCountedPollCarriesNoKillRig
func pollBegun(string, int64, int64, int64) {}

func pollEnded() {}
