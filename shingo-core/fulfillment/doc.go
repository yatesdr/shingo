// Package fulfillment acquires the orders in the acquiring set
// (protocol.IsAcquiring: pending and queued). A pass asks each one once,
// dispatches one it can source and parks one it cannot, queued with its cause.
// One worker, started by StartPeriodicSweep, runs the passes: the engine's
// event handlers ask it for one (Trigger, on dispatch.waitPopulations'
// acquiring row), and so does its periodic timer, the sweep behind them
// (docs/sweeps-and-monitors.md). A pass, Door and AcquireOne hold one lock.
// The Scanner imports no engine: it depends on the Store, Dispatcher,
// Lifecycle, BinFinder and Claimer interfaces (store.go, dispatcher.go), and
// on callbacks that tell a station and fail an order (NewScanner).
package fulfillment
