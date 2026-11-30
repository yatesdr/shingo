package protocol

import (
	"database/sql/driver"
	"errors"
)

// SwapMode is the step-list shape a process node claim's swap follows, stored
// and sent as its plain string.
//
// A gate should read the steps or a property declared on the claim, never the
// mode name: a name branch is silently wrong for the next mode added. The pair
// rule (shingo-core/dispatch/complex_pair.go) is the model. Code that chooses
// or costs the step list itself may switch on the mode (the step builders,
// simcalc's fleetMovesPerSwap, ConfigurableSwapModes). manual_swap marks a
// loader node, not a shape: ask domain.NodeClaim.IsLoaderNode on the Edge,
// plantspec.Claim.IsLoader on Core.
// PIN: TestLoaderQuestionHasOneDerivationPoint
type SwapMode string

// The swap modes. Each value is the string a claim's swap_mode column and
// wire field carry.
const (
	// SwapModeSimple is the retired "simple" mode: not configurable
	// (UpsertClaim and plantspec.Validate refuse it), and nothing stamps it at
	// runtime. A legacy stored row may still carry it; a reader should answer
	// such a row as a type with no swap of its own, as the Edge's
	// noSwapOfItsOwn does. See ConfigurableSwapModes.
	SwapModeSimple             SwapMode = "simple"
	SwapModeSingleRobot        SwapMode = "single_robot"
	SwapModeTwoRobot           SwapMode = "two_robot"
	SwapModeTwoRobotPressIndex SwapMode = "two_robot_press_index"
	SwapModeSequential         SwapMode = "sequential"
	SwapModeManualSwap         SwapMode = "manual_swap"
)

// String satisfies fmt.Stringer.
func (m SwapMode) String() string { return string(m) }

// IsTwoRobot reports whether this mode requires two-robot coordination
// (paired supply/removal legs with sibling linking). Centralised here so
// new two-robot variants only need to be added in one place.
//
// Note: the edge-local "press_position" marker deliberately returns false —
// per-position claims fan out to the single-position builder, not the
// two-robot coordination path. See the Edge engine's
// PlanPressPositions and flowspec.SwapModePressPosition.
func (m SwapMode) IsTwoRobot() bool {
	return m == SwapModeTwoRobot || m == SwapModeTwoRobotPressIndex
}

// Scan implements sql.Scanner for reading from a database column.
// Mirrors protocol.Status — accepts string or []byte; NULL becomes empty.
// No validation against AllSwapModes(); historical rows must still load.
func (m *SwapMode) Scan(v any) error {
	return ScanEnumNamed(m, v, "protocol.SwapMode.Scan")
}

// Value implements driver.Valuer for writing to a database column.
func (m SwapMode) Value() (driver.Value, error) {
	return ValueEnum(m)
}

// AllSwapModes returns every defined swap mode, configurable or not: the set
// a reader of a stored, sent or synthesized mode answers for
// (flowspec.Export, shared/saverules).
func AllSwapModes() []SwapMode {
	return []SwapMode{
		SwapModeSimple,
		SwapModeSingleRobot,
		SwapModeTwoRobot,
		SwapModeTwoRobotPressIndex,
		SwapModeSequential,
		SwapModeManualSwap,
	}
}

// ErrInvalidSwapMode marks a claim rejected because its swap_mode is missing or
// not configurable — blank, the retired "simple", the in-memory-only
// "press_position" marker, a typo, or a stale import value. It's a client input
// problem, so HTTP handlers map it to 400 rather than 500. Callers wrap it with
// %w; the StyleService and store layers forward the error verbatim, so
// errors.Is sees it end to end.
var ErrInvalidSwapMode = errors.New("invalid swap_mode")

// ConfigurableSwapModes returns the swap modes a style node claim may store:
// AllSwapModes minus the two below, which stay in AllSwapModes and on the wire.
//
//	simple       a legacy stored row may carry it; no swap builder has an arm for it.
//	manual_swap  domain.Loader.SynthClaim stamps it on an in-memory claim. A loader
//	             window is Core-owned topology sent on every node-list sync, so a
//	             stored copy would be a second authority: SetCoreLoaders moves any
//	             it finds to style_node_claims_quarantine.
//
// Three gates key on this set: store/processes.UpsertClaim,
// domain.ValidateNodeClaim and seeddev's raw INSERT
// (shingo-core/cmd/seeddev/seed_edge.go, a hand mirror: it cannot import the
// Edge module), so dropping a value makes seeddev refuse every plants/*.yaml
// that uses it. The editor's picker is composer-model.js MODES, held to this
// set by TestComposerModesMatchProtocol; what the editor offers is another question.
func ConfigurableSwapModes() []SwapMode {
	return []SwapMode{
		SwapModeSingleRobot,
		SwapModeTwoRobot,
		SwapModeTwoRobotPressIndex,
		SwapModeSequential,
	}
}
