package engine

import "shingo/protocol"

// completionCase is one row of the order-completion table that
// handleNodeOrderCompleted walks for a confirmed order. Match is the row's
// side-effect-free predicate; the lazy Claim and ToClaim on
// orderCompletionCtx keep a second Match from re-reading them. Apply runs the
// row's effects and returns whether the row handled the order, which stops the
// walk; every row's Apply returns true, Match being its gate.
type completionCase struct {
	Name  string
	Match func(*orderCompletionCtx) bool
	Apply func(*Engine, *orderCompletionCtx) bool
}

// matchAlways is the gate of the terminal row, normal_replenishment.
func matchAlways(*orderCompletionCtx) bool { return true }

// completionChain is the completion precedence, walked top-down: the first
// row whose Match passes handles the order. A changeover's Order B (the old
// material's release, as a complex swap or evacuate, then as anything else)
// and Order A (the new carrier) come first, then an L1 confirmed at a produce
// loader window (its pointers cleared, no L2), a move at a manual_swap node,
// and normal replenishment as the fallback. Neither side cycle's second leg is
// a row: CLEAR files the U2 (createUnloaderEmptyOut) and LOAD the L2
// (fileLoadedOutbound), the act that knows what the carrier holds, since Core
// confirms a Core-born empty whether or not anyone has loaded it.
var completionChain = []completionCase{
	{Name: "order_b_complex", Match: matchOrderBComplex, Apply: applyOrderBComplex},
	{Name: "order_b_simple", Match: matchOrderBSimple, Apply: applyOrderBSimple},
	{Name: "changeover_release", Match: matchChangeoverRelease, Apply: applyChangeoverRelease},
	{Name: "loader_empty_in", Match: matchLoaderEmptyIn, Apply: applyLoaderEmptyIn},
	{Name: string(protocol.SwapModeManualSwap), Match: matchManualSwap, Apply: applyManualSwap},
	{Name: "normal_replenishment", Match: matchAlways, Apply: applyNormalReplenishmentTerminal},
}

// applyNormalReplenishmentTerminal adapts handleNormalReplenishment (void
// terminal handler) to the completionCase.Apply signature, returning true
// so the dispatcher exits the loop.
func applyNormalReplenishmentTerminal(e *Engine, ctx *orderCompletionCtx) bool {
	e.handleNormalReplenishment(ctx)
	return true
}
