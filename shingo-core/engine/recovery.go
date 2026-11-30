package engine

func (e *Engine) ReapplyOrderCompletion(orderID int64, actor string) error {
	return e.recovery.ReapplyOrderCompletion(orderID, actor)
}

func (e *Engine) ForceConfirmDelivered(orderID int64, actor string) error {
	return e.recovery.ForceConfirmDelivered(orderID, actor)
}

func (e *Engine) ReleaseTerminalBinClaim(binID int64, actor string) error {
	return e.recovery.ReleaseTerminalBinClaim(binID, actor)
}

// The staged-bin release with an actor is e.Recovery().ReleaseStagedBin.

func (e *Engine) CancelStuckOrder(orderID int64, actor string) error {
	return e.recovery.CancelStuckOrder(orderID, actor)
}

func (e *Engine) RecoverFaultedOrder(orderID int64, actor string) error {
	return e.recovery.RecoverFaultedOrder(orderID, actor)
}

func (e *Engine) ReissueTerminate(orderID int64, actor string) error {
	return e.recovery.ReissueTerminate(orderID, actor)
}
