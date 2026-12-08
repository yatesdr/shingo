// Package fleet is Core's vendor-neutral face of a robot fleet: Backend and
// the optional capabilities a backend may add, which callers find by type
// assertion. seerrds implements it over SEER RDS, simulator in process.
package fleet

import (
	"context"
	"time"
)

// Backend is the vendor-neutral interface for fleet management systems.
// Implementations wrap vendor-specific APIs (Seer RDS, MiR, Locus, etc.).
type Backend interface {
	// CreateOrder creates a block-based order at the fleet backend, the one
	// create for both lifecycles: Complete=true (a simple order, a cleaning
	// pass) has the fleet finish the order when its blocks do; Complete=false
	// (a complex order, a lane-gated one) leaves it staged, and ReleaseOrder
	// appends blocks and later marks it complete.
	CreateOrder(req CreateOrderRequest) (TransportOrderResult, error)

	// CancelOrder cancels a previously dispatched order.
	CancelOrder(vendorOrderID string) error

	// SetOrderPriority changes the priority of an active order.
	SetOrderPriority(vendorOrderID string, priority int) error

	// Ping checks connectivity to the fleet backend.
	Ping() error

	// Name returns a human-readable name for this backend (e.g. "SEER RDS").
	Name() string

	// MapState translates a vendor-specific state string to a dispatch status.
	MapState(vendorState string) string

	// IsTerminalState returns true if the vendor state represents a terminal state.
	IsTerminalState(vendorState string) bool

	// ReleaseOrder appends blocks to a staged order. When complete is true the
	// order is marked finished (no more blocks will follow). When complete is
	// false the order stays staged so the robot can dwell at the next wait point.
	ReleaseOrder(vendorOrderID string, blocks []OrderBlock, complete bool) error

	// Reconfigure applies configuration changes at runtime.
	Reconfigure(cfg ReconfigureParams)
}

// ReconfigureParams holds typed configuration for fleet runtime reconfiguration.
type ReconfigureParams struct {
	BaseURL string
	Timeout time.Duration
	// FaultGrace is the faulted-order grace period. Zero means "leave it
	// alone" — backends that don't track faults ignore it entirely.
	FaultGrace time.Duration
}

// CreateOrderRequest contains the vendor-neutral parameters for creating a
// block-based order (Backend.CreateOrder): a block list and the lifecycle.
type CreateOrderRequest struct {
	OrderID    string // ShinGo-generated order ID, prefixed dispatch.VendorIDPrefix
	ExternalID string // Edge UUID for correlation
	Blocks     []OrderBlock
	Priority   int
	RobotGroup string // SEER robot-dispatch group (→ rds.SetOrderRequest.Group); "" = vendor default
	// Vehicle pins the order to one robot (→ rds.SetOrderRequest.Vehicle).
	// Empty, the normal case, lets the fleet assign: which robot does a job is
	// the fleet's decision. Two orders are about one robot and pin it: a
	// carried-bin recovery (dispatch.pinnedVehicleFor) and a maintenance
	// call-over (engine's dispatchMaintenance). A pin to a robot the fleet
	// will not dispatch sits forever, so both callers check the robot is
	// callable before pinning — the call-over's guard is CallRefusal, which
	// refuses an off-dispatch or in-error robot, because Release completes
	// the pinned order and a queued drive would carry the robot to the
	// maintenance spot after it went back to work.
	Vehicle string
	// KeyRoute is the order's via-waypoints, in order (→
	// rds.SetOrderRequest.KeyRoute), a robot-selection hint; nil lets SEER pick.
	// Dispatch copies domain.Order.KeyRoute, which complex intake takes from the
	// Edge claim's routing, so it is nil on every order no claim configures.
	// The vendor's rules (real map points only; a bad point ends the waybill at
	// issue) are in docs/rds-api-reference.md, "Robot-selection hints".
	// PIN: TestDispatchDirect_CarriesTheOrdersKeyRoute
	KeyRoute []string
	// KeyTask is the sibling hint (→ rds.SetOrderRequest.KeyTask): "load",
	// "unload", or "" to let SEER pick. Dispatch copies domain.Order.KeyTask;
	// no Edge sends one (protocol.ComplexOrderRequest.KeyTask).
	KeyTask string
	// Complete marks the order finished once its blocks complete; false leaves
	// it staged for ReleaseOrder to append to (Backend.CreateOrder).
	Complete bool
}

// PositionGate answers whether a robot may complete a block at a location now:
// the one-bin-per-node rule, taught to the simulator. A real robot stalls at an
// occupied position and its block never finishes; the simulator completes
// blocks on a timer, and a delivery onto an occupied node would have Core evict
// the bin it finds there as a stale record. Only a placement can be held: a
// pickup or a wait held would deadlock the robot against the bin it came for.
// The engine implements it (Engine.CanEnterPosition); real backends do not
// implement PositionGated.
// PIN: TestPositionGate_HoldsWhenAnotherOrderOwnsTheBin
// PIN: TestPositionGate_NeverHoldsAPickup
type PositionGate interface {
	// CanEnterPosition reports whether vendorOrderID's robot may complete a block
	// at location now that does action (OrderBlock.Action, Core's own label).
	// A Held result means retry on a later tick; its Reason is the line for the
	// sim log.
	CanEnterPosition(vendorOrderID, location, action string) PositionHold
}

// PositionHold is the answer to a PositionGate question; Held=false is a pass.
// A hold carries the log line and, apart from it, who owns the bin in the way
// (BlockerClaimedBy, nil for nobody). The simulator's driver acts on that:
// a hold behind another order's bin ends when that order moves it, a hold
// behind a bin nobody owns has nothing scheduled to clear it, and the two warn
// on different clocks.
type PositionHold struct {
	Held             bool
	Reason           string // human-readable line for the sim log
	BlockerClaimedBy *int64 // the order that owns the blocking bin; nil = claimed by nobody
}

// PositionGated is the optional setter a backend exposes to receive a
// PositionGate. The simulator implements it; the engine wires itself in by a
// type assertion, as it does for DriverStarter.
type PositionGated interface {
	SetPositionGate(g PositionGate)
}

// DriverStarter is an optional interface implemented by fleet backends whose
// driver goroutine must launch AFTER the engine's event handlers are wired
// (the sim driver, which emits FINISHED events immediately, would fire into
// a dead handler before wireEventHandlers). Backends that don't need deferred
// start simply omit it; the engine checks with a type assertion.
type DriverStarter interface {
	StartDriver(ctx context.Context) error
}

// TransportOrderResult contains the result of a successful order creation.
type TransportOrderResult struct {
	VendorOrderID string // The ID assigned by the vendor system
}

// OrderBlock describes a single block in a fleet order.
type OrderBlock struct {
	BlockID  string
	Location string
	// BinTask is the vendor's action key, a free string keyed on the location
	// in the vendor's scene: dispatch sends JackLoad, JackUnload and Wait, and a
	// payload's advanced load sequence sends its own names.
	BinTask string
	// Action is Core's own label for what the block does: protocol.ActionPickup,
	// ActionDropoff, ActionWait, or "" for a block of no step's kind. Set where
	// the block is built (dispatch's stepsToBlocks) and recorded on the order
	// (orders.block_actions) so a finished block is read from Core's record,
	// not from its BinTask. It is not on the wire: the SEER adapter copies
	// BlockID, Location and BinTask only; the simulator, which keeps the blocks
	// it is handed, reads it.
	// PIN: TestWireBytes_ActionIsNotOnTheWire
	Action string
}
