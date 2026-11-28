//go:build docker

package scenarios

import (
	"shingo/protocol"
	"shingoedge/domain"
	"shingoedge/store"
	"shingoedge/store/processes"
)

// upsertClaimLegacySimple upserts a style node claim, transparently tolerating
// the retired "simple" swap mode. The ingress lockdown made the store allowlist
// reject "simple" as a configurable mode; it survives only as legacy DB rows.
// Several release scenarios use "simple" as a cheap base mode, so those seeds
// must still produce a swap_mode='simple' row. (A changeover out of such a row
// is refused by name: the planner's bare-move default was removed in brief K.)
//
// For "simple" it upserts with a configurable placeholder (to pass the
// allowlist), then rewrites swap_mode directly — exactly the pre-lockdown row
// shape the read path still tolerates. Every other mode passes straight through
// to UpsertStyleNodeClaim with identical behavior, including fail-loud on a
// blank mode. Scenario claim seeds route through this shim instead of calling
// UpsertStyleNodeClaim directly (a mechanical sed), so a single seam owns the
// legacy-simple accommodation.
func upsertClaimLegacySimple(db *store.DB, in processes.NodeClaimInput) (int64, error) {
	if in.SwapMode != protocol.SwapModeSimple {
		return db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, in)
	}
	in.SwapMode = protocol.SwapModeSequential // placeholder to pass the allowlist
	id, err := db.UpsertStyleNodeClaim(domain.CoreNodeKinds{}, in)
	if err != nil {
		return id, err
	}
	if _, err := db.DB.Exec(`UPDATE style_node_claims SET swap_mode='simple' WHERE id=?`, id); err != nil {
		return id, err
	}
	return id, nil
}
