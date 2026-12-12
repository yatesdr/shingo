package store

// Delegate file: the Global Parameter pull history lives in
// store/globalparams/ (package globalparamsstore — the store-side name; the
// domain types are the top-level shingocore/globalparams package the rows
// are computed in). The pull handler reaches this through
// service.GlobalParamsService.

import (
	"context"

	globalparamsstore "shingocore/store/globalparams"
)

// SaveGlobalParamsPull appends one robot's pull row. Params must already be
// sanitized (credential values fingerprinted) — the store trusts its one
// caller, the pull handler, on that.
func (db *DB) SaveGlobalParamsPull(ctx context.Context, p globalparamsstore.Pull) error {
	return globalparamsstore.SavePull(ctx, db.DB, p)
}

// LatestGlobalParamsPulls reads the newest pull row per robot, ordered by
// vehicle.
func (db *DB) LatestGlobalParamsPulls(ctx context.Context) ([]globalparamsstore.Pull, error) {
	return globalparamsstore.LatestPulls(ctx, db.DB)
}
