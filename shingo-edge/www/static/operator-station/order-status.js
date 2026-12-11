// Order-status predicates for the operator-station HMI.
//
// Each array mirrors a Go projector in protocol/status.go (TerminalStatusSQLList,
// PreDispatchStatusSQLList, VendorTrackedStatusSQLList): a Go test reads this
// file's literals and fails on a status one side has and the other lacks,
// compared sorted, so a new status goes in the protocol map and here together.
// PIN: TestOrderStatusJSAgreesWithProtocol
// The file is not generated from Go: it is small and seldom changes, and the
// drift test is what holds the two sides together.

export const TERMINAL_STATUSES = ['cancelled', 'confirmed', 'failed', 'skipped'];

// OPERATOR_VISIBLE_STATUSES was deleted: each surface spells its own window (the Edge's is operatorWindowSQL).

// PRE_DISPATCH_STATUSES: born, waiting, and no robot committed yet, the
// demand card's question (isPreDispatch). It is asked here and not with
// literals, which once left a waiting status out (the story is in
// TestOrderStatusJSAgreesWithProtocol's doc, its pin).
export const PRE_DISPATCH_STATUSES = ['pending', 'queued'];

// VENDOR_TRACKED_STATUSES: the fleet holds the order and Core watches it, so
// Core sends its robot's position (protocol.IsVendorTracked; PIN:
// TestOrderStatusJSAgreesWithProtocol). The robot panel's "has a robot" is
// this plus a robot id (operator-robot-panel.js robotOrders). A reshuffling
// parent is not in it: Core tracks its child legs.
export const VENDOR_TRACKED_STATUSES = ['dispatched', 'faulted', 'in_transit', 'staged'];

export function isVendorTracked(status) {
    return VENDOR_TRACKED_STATUSES.includes(status);
}

export function isTerminal(status) {
    return TERMINAL_STATUSES.includes(status);
}

// isActive is the inverse of isTerminal. Most callers want "filter to
// the orders I still care about" which is exactly !isTerminal — this
// helper makes the intent explicit at the call site.
export function isActive(status) {
    return !isTerminal(status);
}

// isPreDispatch is "waiting, nothing is moving yet" — the demand-card question.
export function isPreDispatch(status) {
    return PRE_DISPATCH_STATUSES.includes(status);
}
