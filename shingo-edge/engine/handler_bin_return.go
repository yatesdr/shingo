// handler_bin_return.go — Edge handler for SubjectBinReturn.
//
// Core sends it when a bin that a cancelled or failed order left on a robot's
// deck, or set down short of its last drop, is being taken home, has been, or
// is held for an engineer. NOTICE ONLY: the order is already terminal here, so
// nothing about its lifecycle moves, and no lineside count changes. The notice
// is stored in bin_returns, keyed by the order's uuid and the bin's label, and
// the orders board and the changeover row print a line per bin from it.

package engine

import (
	"shingo/protocol"
	"shingoedge/store"
)

// HandleBinReturn stores Core's BinReturn notice. Best-effort — failures log
// and continue. Out-of-order arrival is handled by the store's precedence
// rule (store.BinReturnSupersedes): nothing replaces a returned but another,
// and between returning and held the one Core said last stands.
//
// An order uuid this station does not know is still stored: the row is
// display-only and costs nothing if nothing ever joins to it.
func (e *Engine) HandleBinReturn(br protocol.BinReturn) {
	wrote, err := e.db.UpsertBinReturn(store.BinReturn{
		OrderUUID:   br.OrderUUID,
		BinLabel:    br.BinLabel,
		PayloadCode: br.PayloadCode,
		State:       br.State,
		Destination: br.Destination,
		Reason:      br.Reason,
		UpdatedAt:   br.At,
	})
	if err != nil {
		e.logFn("bin_return: order=%s state=%s: %v", br.OrderUUID, br.State, err)
		return
	}
	if !wrote {
		e.logFn("bin_return: order=%s state=%s arrived behind the stored one; kept that",
			br.OrderUUID, br.State)
	}
}
