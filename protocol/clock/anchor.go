package clock

import (
	"fmt"
	"os"
	"time"
)

// AnchorEnv is the environment variable carrying the run's shared sim anchor,
// as an RFC3339 instant. Core and Edge read it through ResolveAnchor at sim
// startup (soakstat does too), one function for the reason BuildSimClock is
// one: the anchor is only useful if every process in the run computes
// simulated time from the same one.
const AnchorEnv = "SHINGO_SIM_ANCHOR"

// ResolveAnchor returns the (epoch, anchorWall) pair the sim clock is built
// from: the AnchorEnv instant as both when it is set, else the config pair
// unchanged, and source ("config" or AnchorEnv) for the caller's banner. Equal
// epoch and anchor build a SimSyncedRunning clock (BuildSimClock); replaying
// history, an epoch before its anchor, stays a config matter with the env
// unset. The anchor comes from the run, not the YAML: a fixed literal drifts
// (speed-1)× further from wall every day. It reads the anchor rather than
// minting one, since a new anchor over rows already written puts simulated time
// behind them; the bring-up mints it with fresh volumes (scripts/sim-anchor.sh).
// PIN: TestResolveAnchor_EnvBecomesEpochAndAnchorAndSelectsSyncedRunning
func ResolveAnchor(epoch, anchorWall time.Time) (outEpoch, outAnchor time.Time, source string, err error) {
	raw, ok := os.LookupEnv(AnchorEnv)
	if !ok || raw == "" {
		return epoch, anchorWall, "config", nil
	}
	t, perr := time.Parse(time.RFC3339, raw)
	if perr != nil {
		// Refused, not ignored: a fallback would silently restore the config
		// clock under an env var someone set to control it.
		// PIN: TestResolveAnchor_MalformedIsRefused
		return time.Time{}, time.Time{}, "", fmt.Errorf(
			"%s=%q is not an RFC3339 instant (want e.g. 2026-09-06T14:00:00Z): %w",
			AnchorEnv, raw, perr)
	}
	return t.UTC(), t.UTC(), AnchorEnv, nil
}
